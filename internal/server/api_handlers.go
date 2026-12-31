package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/proshik/krill/internal/api"
)

// errAPIIdentityMissing is a defensive "this should never happen" error: every
// route under this file sits behind RequireAPIToken, which always stashes an
// Identity before calling the handler. Handling the missing case anyway (as
// an internal error, not a 4xx) means a future routing mistake that skips the
// middleware fails loudly instead of silently, e.g., zero-valuing the caller.
var errAPIIdentityMissing = errors.New("api: identity missing from request context")

// writeAPIJSON writes v as a 200 JSON response. Error responses go through
// writeAPIError instead, which sets its own status.
func writeAPIJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// Provisioning keeps its own empty-body and decoding rules.
func decodeAPIBody(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return api.Invalid(fmt.Sprintf("invalid JSON body: %v", err))
	}
	return nil
}

// apiVerbs are the recognized trailing-segment verbs on /api/v1/apps/*.
var apiVerbs = map[string]bool{
	"logs":              true,
	"env":               true,
	"deployments":       true,
	"deploy":            true,
	"rebuild":           true,
	"reload":            true,
	"stop":              true,
	"domains":           true,
	"db-links":          true,
	"unlink-database":   true,
	"config":            true,
	"source":            true,
	"autodeploy":        true,
	"autodeploy-secret": true,
	"domain-status":     true,
	"link":              true,
	"egress":            true,

	"volumes":         true,
	"ports":           true,
	"healthcheck":     true,
	"resources":       true,
	"placement":       true,
	"env-batch":       true,
	"domain-settings": true,
	"domain-paths":    true,
	"domain-detach":   true,
	"apply-settings":  true,
	"rollback":        true,
}

// SplitAppRef accepts a decoded wildcard. A three-part name always means
// status, even when the application's name is also a registered suffix.
func SplitAppRef(rest string) (ref, verb string) {
	rest = strings.TrimRight(rest, "/")
	if i := strings.LastIndexByte(rest, '/'); i >= 0 && apiVerbs[rest[i+1:]] && api.ValidAppRef(rest[:i]) {
		return rest[:i], rest[i+1:]
	}
	return rest, ""
}

// apiWhoami reports the caller's own resolved identity.
func (s *Server) apiWhoami(w http.ResponseWriter, r *http.Request) {
	ident, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	res, err := s.apiSvc.Whoami(r.Context(), ident)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	w.Header().Set("Krill-App-References", "exact")
	writeAPIJSON(w, res)
}

// apiListApps lists every application in the caller's organization.
func (s *Server) apiListApps(w http.ResponseWriter, r *http.Request) {
	ident, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	apps, err := s.apiSvc.ListApps(r.Context(), ident)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	writeAPIJSON(w, apps)
}

// The stock and fixed routers share the split but not the operation allowlist.
func (s *Server) apiAppRouter(w http.ResponseWriter, r *http.Request) {
	s.dispatchAPIApp(w, r, false)
}

func (s *Server) apiInstalledIngressAppRouter(w http.ResponseWriter, r *http.Request) {
	s.dispatchAPIApp(w, r, true)
}

func (s *Server) dispatchAPIApp(w http.ResponseWriter, r *http.Request, installedIngress bool) {
	rest := chi.URLParam(r, "*")
	// Chi routes RawPath when present, otherwise the already decoded Path.
	// An escaped separator must never create a segment or a trailing slash.
	if r.URL.RawPath != "" {
		decoded, err := url.PathUnescape(rest)
		if err != nil || strings.Count(decoded, "/") != strings.Count(rest, "/") {
			rest = ""
		} else {
			rest = decoded
		}
	}
	ref, verb := SplitAppRef(rest)

	if installedIngress {
		allowed := false
		switch r.Method {
		case http.MethodGet:
			switch verb {
			case "", "logs", "env", "deployments", "config":
				allowed = true
			}
		case http.MethodPost:
			allowed = verb == "env" || verb == "deploy"
		}
		if !allowed {
			installedIngressAPIDenied(w, r)
			return
		}
	}

	switch {
	case r.Method == http.MethodGet && verb == "":
		s.apiAppStatus(w, r, ref)
	case verb == "" && !api.ValidAppRef(ref):
		writeAPIError(w, r, api.Invalid("expected a numeric application id or project/environment/app"))
	case r.Method == http.MethodGet && verb == "logs":
		s.apiAppLogs(w, r, ref)
	case r.Method == http.MethodGet && verb == "env":
		s.apiListEnv(w, r, ref)
	case r.Method == http.MethodGet && verb == "deployments":
		s.apiListDeployments(w, r, ref)
	case r.Method == http.MethodGet && verb == "config":
		w.Header().Set("Cache-Control", "no-store")
		s.apiAppConfig(w, r, ref)
	case (r.Method == http.MethodGet || r.Method == http.MethodPut) && verb == "autodeploy":
		s.apiAutoDeploy(w, r, ref, false)
	case r.Method == http.MethodPut && verb == "autodeploy-secret":
		s.apiAutoDeploy(w, r, ref, true)
	case (r.Method == http.MethodGet || r.Method == http.MethodPut) && verb == "source":
		s.apiAppSource(w, r, ref)
	case (r.Method == http.MethodGet || r.Method == http.MethodPut) && verb == "placement":
		s.apiPlacement(w, r, ref)
	case r.Method == http.MethodPut && verb == "resources":
		s.apiResources(w, r, ref)
	case r.Method == http.MethodPut && (verb == "volumes" || verb == "ports" || verb == "healthcheck" || verb == "env-batch"):
		s.apiRuntimeSettings(w, r, ref, verb)
	case (r.Method == http.MethodGet || r.Method == http.MethodPut) && verb == "domain-paths":
		s.apiDomainAssignment(w, r, ref, false)
	case r.Method == http.MethodPost && verb == "domain-detach":
		s.apiDomainAssignment(w, r, ref, true)
	case (r.Method == http.MethodGet || r.Method == http.MethodPut) && verb == "domain-settings":
		s.apiDomainSettings(w, r, ref)
	case r.Method == http.MethodGet && verb == "domain-status":
		s.apiDomainStatus(w, r, ref)
	case r.Method == http.MethodGet && verb == "link":
		s.apiAppLink(w, r, ref)
	case r.Method == http.MethodPut && verb == "egress":
		s.apiSetAppEgress(w, r, ref)
	case r.Method == http.MethodPost && verb == "deploy":
		s.apiDeploy(w, r, ref)
	case r.Method == http.MethodPost && verb == "apply-settings":
		s.apiApplySettings(w, r, ref)
	case r.Method == http.MethodPost && verb == "rollback":
		s.apiRollback(w, r, ref)
	case r.Method == http.MethodPost && verb == "rebuild":
		s.apiRebuild(w, r, ref)
	case r.Method == http.MethodPost && verb == "reload":
		s.apiReload(w, r, ref)
	case r.Method == http.MethodPost && verb == "stop":
		s.apiStop(w, r, ref)
	case r.Method == http.MethodPost && verb == "env":
		s.apiSetEnv(w, r, ref)
	case r.Method == http.MethodPost && verb == "domains":
		s.apiAddDomain(w, r, ref)
	case r.Method == http.MethodGet && verb == "db-links":
		s.apiDatabaseLinks(w, r, ref)
	case r.Method == http.MethodPost && verb == "unlink-database":
		s.apiUnlinkDatabase(w, r, ref)
	case r.Method == http.MethodPost && verb == "db-links":
		s.apiLinkDatabase(w, r, ref)
	default:
		http.NotFound(w, r)
	}
}

// apiAppStatus reports one application's live status.
func (s *Server) apiAppStatus(w http.ResponseWriter, r *http.Request, ref string) {
	ident, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	status, err := s.apiSvc.AppStatus(r.Context(), ident, ref)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	writeAPIJSON(w, status)
}

// apiAppLogs reads an application's runtime log. Query parameters: tail
// (line count, clamped server-side), level (minimum severity filter), since,
// until, contains, and wait_for with timeout (seconds) to wait for a line.
// Numbers are parsed defensively — a non-numeric tail is api.Invalid, not a
// panic or a silently-ignored value. Without wait_for the answer is the
// array of lines; with it, the wait's result object.
func (s *Server) apiAppLogs(w http.ResponseWriter, r *http.Request, ref string) {
	ident, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	q := r.URL.Query()
	tail, err := queryInt(q.Get("tail"), "tail")
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	timeout, err := queryInt(q.Get("timeout"), "timeout")
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	res, err := s.apiSvc.Logs(r.Context(), ident, ref, api.LogsInput{
		Tail: tail, Level: q.Get("level"), Since: q.Get("since"), Until: q.Get("until"),
		Contains: q.Get("contains"), WaitFor: q.Get("wait_for"), Timeout: timeout,
	})
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	writeAPIJSON(w, res)
}

// queryInt parses an optional numeric query parameter; "" is 0.
func queryInt(v, name string) (int, error) {
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, api.Invalid(fmt.Sprintf("%s must be a number, got %q", name, v))
	}
	return n, nil
}

// apiListEnv lists an application's environment variable names — never values.
func (s *Server) apiListEnv(w http.ResponseWriter, r *http.Request, ref string) {
	ident, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	keys, err := s.apiSvc.ListEnv(r.Context(), ident, ref)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	writeAPIJSON(w, keys)
}

// apiListDeployments lists an application's deployment history. Query
// parameter: limit (row count, clamped server-side), parsed defensively.
func (s *Server) apiListDeployments(w http.ResponseWriter, r *http.Request, ref string) {
	ident, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	limit := 0
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeAPIError(w, r, api.Invalid(fmt.Sprintf("limit must be a number, got %q", v)))
			return
		}
		limit = n
	}
	deps, err := s.apiSvc.ListDeployments(r.Context(), ident, ref, limit)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	writeAPIJSON(w, deps)
}

// apiDeploymentStatus reports one deployment's status and bounded build log;
// ?wait= (seconds, max 120) first waits while it is still running.
// A deployment is addressed directly by numeric id (no app in the path), so
// unlike the /apps/* routes it is registered as an ordinary chi path param.
func (s *Server) apiDeploymentStatus(w http.ResponseWriter, r *http.Request) {
	ident, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	raw := chi.URLParam(r, "deployID")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		writeAPIError(w, r, api.Invalid(fmt.Sprintf("deployment id must be a number, got %q", raw)))
		return
	}
	wait, err := queryInt(r.URL.Query().Get("wait"), "wait")
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	detail, err := s.apiSvc.DeploymentStatusWait(r.Context(), ident, id, wait)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	writeAPIJSON(w, detail)
}

func readAppWrite[T any](w http.ResponseWriter, r *http.Request, ref string, decode func(string, []byte) (T, error)) (api.Identity, T, bool) {
	return readAuthorizedAppWrite(w, r, ref, api.CheckAppWriteAccess, decode)
}

func readAuthorizedAppWrite[T any](w http.ResponseWriter, r *http.Request, ref string, authorize func(api.Identity) error, decode func(string, []byte) (T, error)) (api.Identity, T, bool) {
	id, ok := api.IdentityFrom(r.Context())
	rc := http.NewResponseController(w)
	fail := func(err error) (api.Identity, T, bool) {
		// HTTP/1 drains a short unread body even after sending Connection: close.
		if r.ProtoMajor == 1 {
			w.Header().Set("Connection", "close")
			_ = rc.SetReadDeadline(time.Now())
		}
		writeAPIError(w, r, err)
		var zero T
		return id, zero, false
	}
	if !ok {
		return fail(errAPIIdentityMissing)
	}
	if err := authorize(id); err != nil {
		return fail(err)
	}
	if err := rc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		// In-process handlers have no socket. Never proceed unbounded on a real server.
		if !errors.Is(err, http.ErrNotSupported) || r.Context().Value(http.ServerContextKey) != nil {
			return fail(api.Unavailable("cannot bound application request"))
		}
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, api.RuntimeBodyLimit))
	if err != nil {
		return fail(api.Invalid("expected a complete application request"))
	}
	_ = rc.SetReadDeadline(time.Time{})
	in, err := decode(ref, raw)
	if err != nil {
		writeAPIError(w, r, err)
		return id, in, false
	}
	return id, in, true
}

func (s *Server) apiDeploy(w http.ResponseWriter, r *http.Request, ref string) {
	ident, req, ok := readAppWrite(w, r, ref, api.DecodeDeploy)
	if !ok {
		return
	}
	res, err := s.apiSvc.Deploy(r.Context(), ident, ref, req.Tag)
	if err != nil {
		writeAPIError(w, r, api.AppWriteError(err))
		return
	}
	logFrom(r).Info("api deploy requested", "app_ref", ref, "deployment_id", res.DeploymentID, "token_id", ident.TokenID, "user_id", ident.UserID)
	writeAPIJSON(w, res)
}

// apiRebuild forces a from-scratch build of a dockerfile app.
func (s *Server) apiRebuild(w http.ResponseWriter, r *http.Request, ref string) {
	ident, _, ok := readAppWrite(w, r, ref, api.DecodeAppAction)
	if !ok {
		return
	}
	res, err := s.apiSvc.Rebuild(r.Context(), ident, ref)
	if err != nil {
		writeAPIError(w, r, api.AppWriteError(err))
		return
	}
	logFrom(r).Info("api rebuild requested", "app_ref", ref, "deployment_id", res.DeploymentID, "token_id", ident.TokenID, "user_id", ident.UserID)
	writeAPIJSON(w, res)
}

// apiReload force-restarts the application's current tasks in place, or
// deploys it when it is stopped.
func (s *Server) apiReload(w http.ResponseWriter, r *http.Request, ref string) {
	ident, _, ok := readAppWrite(w, r, ref, api.DecodeAppAction)
	if !ok {
		return
	}
	res, err := s.apiSvc.Reload(r.Context(), ident, ref)
	if err != nil {
		writeAPIError(w, r, api.AppWriteError(err))
		return
	}
	logFrom(r).Info("api reload requested", "app_ref", ref, "action", res.Action, "deployment_id", res.DeploymentID, "token_id", ident.TokenID, "user_id", ident.UserID)
	writeAPIJSON(w, res)
}

// apiStop scales the application's service to zero replicas.
func (s *Server) apiStop(w http.ResponseWriter, r *http.Request, ref string) {
	ident, _, ok := readAppWrite(w, r, ref, api.DecodeAppAction)
	if !ok {
		return
	}
	if err := s.apiSvc.Stop(r.Context(), ident, ref); err != nil {
		writeAPIError(w, r, api.AppWriteError(err))
		return
	}
	logFrom(r).Info("api stop requested", "app_ref", ref, "token_id", ident.TokenID, "user_id", ident.UserID)
	writeAPIJSON(w, map[string]string{"status": "ok"})
}

func (s *Server) apiSetEnv(w http.ResponseWriter, r *http.Request, ref string) {
	ident, req, ok := readAppWrite(w, r, ref, api.DecodeSetEnv)
	if !ok {
		return
	}
	if err := s.apiSvc.SetEnv(r.Context(), ident, ref, req.Key, req.Value, req.Remove); err != nil {
		writeAPIError(w, r, api.AppWriteError(err))
		return
	}
	logFrom(r).Info("api set env requested", "app_ref", ref, "key", req.Key, "remove", req.Remove, "token_id", ident.TokenID, "user_id", ident.UserID)
	writeAPIJSON(w, map[string]string{"status": "ok"})
}

// envRefParam is the "project/environment" reference of the provisioning
// routes, taken from their two path segments.
func envRefParam(r *http.Request) string {
	return chi.URLParam(r, "project") + "/" + chi.URLParam(r, "env")
}

// apiCreateDatabase creates a logical database in an environment.
func (s *Server) apiCreateDatabase(w http.ResponseWriter, r *http.Request) {
	ident, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	var req api.CreateDatabaseInput
	if err := decodeAPIBody(r, &req); err != nil {
		writeAPIError(w, r, err)
		return
	}
	res, err := s.apiSvc.CreateDatabase(r.Context(), ident, envRefParam(r), req)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("api create database", "env", envRefParam(r), "ldb_id", res.ID, "created", res.Created, "token_id", ident.TokenID, "user_id", ident.UserID)
	writeAPIJSON(w, res)
}

// apiCreateApp creates an image app in an environment (not deployed).
func (s *Server) apiCreateApp(w http.ResponseWriter, r *http.Request) {
	ident, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	var req api.CreateAppInput
	if err := decodeAPIBody(r, &req); err != nil {
		writeAPIError(w, r, err)
		return
	}
	res, err := s.apiSvc.CreateApp(r.Context(), ident, envRefParam(r), req)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("api create app", "env", envRefParam(r), "app_id", res.ID, "created", res.Created, "token_id", ident.TokenID, "user_id", ident.UserID)
	writeAPIJSON(w, res)
}

// apiAddDomain adds a domain to an app.
func (s *Server) apiAddDomain(w http.ResponseWriter, r *http.Request, ref string) {
	ident, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	var req api.DomainInput
	if err := decodeAPIBody(r, &req); err != nil {
		writeAPIError(w, r, err)
		return
	}
	res, err := s.apiSvc.AddDomain(r.Context(), ident, ref, req)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("api add domain", "app_ref", ref, "domain_id", res.ID, "host", res.Host, "created", res.Created, "token_id", ident.TokenID, "user_id", ident.UserID)
	writeAPIJSON(w, res)
}

// apiLinkDatabase links a database to one of an app's variables.
func (s *Server) apiLinkDatabase(w http.ResponseWriter, r *http.Request, ref string) {
	ident, ok := api.IdentityFrom(r.Context())
	if !ok {
		writeAPIError(w, r, errAPIIdentityMissing)
		return
	}
	var req api.LinkDatabaseInput
	if err := decodeAPIBody(r, &req); err != nil {
		writeAPIError(w, r, err)
		return
	}
	res, err := s.apiSvc.LinkDatabase(r.Context(), ident, ref, req)
	if err != nil {
		writeAPIError(w, r, err)
		return
	}
	logFrom(r).Info("api link database", "app_ref", ref, "link_id", res.ID, "var", res.Var, "created", res.Created, "token_id", ident.TokenID, "user_id", ident.UserID)
	writeAPIJSON(w, res)
}
