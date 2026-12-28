// Package mcpsrv is the MCP (Model Context Protocol) adapter over
// internal/api.Service: a streamable-HTTP MCP server exposing the same
// agent-facing operations the REST adapter (internal/server's
// /api/v1) exposes, mapped onto MCP tools instead of HTTP routes. Both
// adapters share the exact same tenancy/permission logic in
// internal/api.Service; this package is deliberately thin — it only reads
// identity, decodes arguments, calls the service, and maps the result or the
// error (see tools.go).
//
// Architecture note (one shared *mcp.Server, identity per request): Server
// builds exactly one *mcp.Server at construction time (New). RequireAPIToken
// (internal/server) authenticates every HTTP request and stashes the resolved
// Identity on its context via api.WithIdentity, but a tool handler cannot read
// it from its own ctx: in a stateful session the SDK runs every handler on the
// context of the request that OPENED the session (initialize), so ctx.Value
// would return the identity of that first request for the session's whole
// life. Instead Handler lifts each request's Identity into an SDK
// auth.TokenInfo (bindSession), which the SDK hands to the handler of that very
// request as req.Extra.TokenInfo — that is where callerIdentity (tools.go)
// reads it. The same TokenInfo's UserID binds the session to the token that
// opened it, so a request presenting another token with a known
// Mcp-Session-Id is refused by the SDK ("session user mismatch", 403).
package mcpsrv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/proshik/krill/internal/api"
)

// serverVersion is reported to MCP clients during initialize. Purely
// descriptive metadata; it has no effect on behavior.
const serverVersion = "0.1.0"

// Server is the MCP adapter: one shared *mcp.Server with all of its tools
// registered once, wrapped in a streamable-HTTP handler that is itself built
// once and reused for every mount point (see Handler).
type Server struct {
	mcpServer *mcp.Server
	handler   http.Handler
}

// New builds the MCP server over svc and registers every tool in the
// registry (see tools.go, toolRegistrations). svc must not be nil.
//
// sessionTimeout bounds how long an idle session is kept before the handler
// closes it (see the SessionTimeout comment in New's options literal below);
// 0 means "never close an idle session", the SDK's zero-value behavior.
func New(svc *api.Service, stateBackups *api.StateBackups, updates *api.Updates, sessionTimeout time.Duration) *Server {
	return newServer(sessionTimeout, func(srv *mcp.Server) {
		registerTools(srv, svc)
		registerStateBackupTools(srv, stateBackups)
		registerUpdateTools(srv, updates)
	})
}

func NewInstalledIngress(svc *api.Service, sessionTimeout time.Duration) *Server {
	allowed := func(name string) bool {
		switch name {
		case toolWhoami, toolListApps, toolAppStatus, toolAppLogs, toolListEnv,
			toolDeployments, toolDeploymentStatus, toolAppConfig, toolSetEnv, toolLinkIngressStatus,
			ingressPrefix + "operation", ingressPrefix + "start", ingressPrefix + "confirm", ingressPrefix + "return":
			return true
		}
		return false
	}
	return newServer(sessionTimeout, func(srv *mcp.Server) {
		for _, tool := range toolRegistrations {
			if tool.name == toolSetEnv {
				registerSetEnv(srv, svc, "The change is only a draft. Fixed-ingress Deploy preserves the running environment; apply the draft in stock Krill after a verified return.")
			} else if allowed(tool.name) {
				tool.register(srv, svc)
			}
		}
		srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
			return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
				if call, ok := req.(*mcp.CallToolRequest); ok && call.Params != nil && strings.HasPrefix(call.Params.Name, "krill_") && !allowed(call.Params.Name) {
					ctx, _, denied := callerIdentity(ctx, call)
					if denied != nil {
						return denied, nil
					}
					return toolError(ctx, &api.Error{Code: api.CodeIngressGatewayLocked, Message: api.IngressGatewayLockedMessage}), nil
				}
				return next(ctx, method, req)
			}
		})
	})
}

func newServer(sessionTimeout time.Duration, register func(*mcp.Server)) *Server {
	impl := &mcp.Implementation{Name: "krill", Version: serverVersion}
	srv := mcp.NewServer(impl, nil)
	register(srv)

	s := &Server{mcpServer: srv}
	// getServer always returns the same *mcp.Server regardless of the
	// request: there is nothing request-specific to bake in at this layer —
	// the caller's Identity reaches each tool through the per-request
	// TokenInfo instead (see the package doc). JSONResponse:true keeps every tools/call response a single JSON
	// body rather than a text/event-stream of one event; both are
	// spec-compliant streamable-HTTP response shapes ($2.1.5 of the MCP
	// spec), and JSON is simpler for a caller (and for this package's own
	// protocol smoke test) to consume without an SSE parser.
	//
	// SessionTimeout reclaims idle sessions. The SDK closes a session only on
	// an explicit DELETE /mcp or a transport error, and its zero value means
	// "never close an idle session" — so an agent that crashes, a CI job that
	// exits, a restarted container or a dropped connection would each leave a
	// session (and the goroutine serving it) alive in both this handler's
	// session table and the shared *mcp.Server's session list, for the life
	// of the process. Krill runs for months as a systemd unit on a small VPS,
	// so that is a slow leak, not a rounding error.
	//
	// DisableLocalhostProtection turns off the SDK's DNS rebinding guard,
	// which 403s any request that arrives on a loopback address with a
	// non-loopback Host header. A reverse proxy on the same host forwarding a
	// domain to 127.0.0.1 sends exactly that, and the guard protects nothing
	// here: every request to /mcp must already carry a bearer token
	// (RequireAPIToken), which a rebound browser page does not have.
	sdk := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{
		JSONResponse:               true,
		SessionTimeout:             sessionTimeout,
		DisableLocalhostProtection: true,
	})
	// auth.RequireBearerToken is the only way to put a TokenInfo where the
	// SDK looks for it (its context key is unexported). It does not verify
	// anything here: RequireAPIToken already did, and bindSession only
	// repackages the Identity it resolved. A request with no Identity (a bare
	// handler in tests) goes straight to the SDK and every tool refuses it.
	bound := auth.RequireBearerToken(bindSession, &auth.RequireBearerTokenOptions{
		AllowMissingExpiration: true,
	})(sdk)
	s.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body := &rpcPostBody{ReadCloser: http.MaxBytesReader(w, r.Body, mcp.DefaultMaxRequestBodyBytes)}
			if r.Context().Value(http.ServerContextKey) != nil {
				body.rc = http.NewResponseController(w)
			}
			r.Body = body
			w = safeRPCWriter{w, body}
		}
		if _, ok := api.IdentityFrom(r.Context()); ok {
			bound.ServeHTTP(w, r)
			return
		}
		sdk.ServeHTTP(w, r)
	})
	return s
}

// go-sdk v1.8.0 decodes a single message or batch without checking for a
// suffix. Validate on first read so its header and session gates still run
// first, but no prefix can reach its decoder. Keep the original argument bytes.
type rpcPostBody struct {
	io.ReadCloser
	rc        *http.ResponseController
	frame     *bytes.Reader
	malformed bool
}

func (b *rpcPostBody) Read(p []byte) (int, error) {
	if b.frame == nil {
		b.frame = new(bytes.Reader)
		if b.rc != nil {
			if err := b.rc.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				return 0, err
			}
		}
		raw, err := io.ReadAll(b.ReadCloser)
		if err != nil {
			return 0, err
		}
		if b.rc != nil {
			if err := b.rc.SetReadDeadline(time.Time{}); err != nil {
				return 0, err
			}
		}
		if len(raw) != 0 && !json.Valid(raw) {
			b.malformed = true
			return 0, errors.New("malformed payload")
		}
		b.frame.Reset(raw)
	}
	n, err := b.frame.Read(p)
	if b.frame.Len() == 0 {
		b.frame.Reset(nil) // Don't retain the POST during a long-running tool call.
	}
	return n, err
}

// The SDK quotes the entire params object on decoding errors, before any
// tool or receiving middleware runs. The SDK writes one complete JSON-RPC
// response, legacy batch or SSE frame per Write. Tool errors are results.
type safeRPCWriter struct {
	http.ResponseWriter
	body *rpcPostBody
}

func (w safeRPCWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w safeRPCWriter) Write(data []byte) (int, error) {
	n := len(data)
	if w.body.malformed || bytes.HasPrefix(data, []byte("malformed payload:")) {
		data = []byte("malformed payload\n")
	} else if bytes.Contains(data, []byte(`"error"`)) {
		var err error
		data, err = redactRPCError(data)
		if err != nil {
			return 0, err
		}
	}
	if _, err := w.ResponseWriter.Write(data); err != nil {
		return 0, err
	}
	return n, nil
}

func redactRPCError(data json.RawMessage) (json.RawMessage, error) {
	// subscriptions/listen forces SSE for the entire legacy batch, even
	// when the handler is configured with JSONResponse.
	if bytes.HasPrefix(data, []byte("event: ")) {
		prefix, payload, ok := bytes.Cut(data, []byte("\ndata: "))
		if !ok || !json.Valid(payload) {
			return nil, errors.New("invalid MCP event")
		}
		msg, err := redactRPCError(bytes.TrimSpace(payload))
		if err != nil {
			return nil, err
		}
		return bytes.Join([][]byte{prefix, []byte("\ndata: "), msg, []byte("\n\n")}, nil), nil
	}
	if data[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(data, &batch); err != nil {
			return nil, err
		}
		for i, msg := range batch {
			var err error
			batch[i], err = redactRPCError(msg)
			if err != nil {
				return nil, err
			}
		}
		return json.Marshal(batch)
	}
	var msg struct {
		ID      json.RawMessage `json:"id"`
		Version string          `json:"jsonrpc"`
		Error   *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &msg) != nil || msg.Error == nil || (msg.Error.Code != jsonrpc.CodeInvalidParams && msg.Error.Code != 0) {
		return data, nil
	}
	msg.Error.Message = "invalid MCP parameters"
	return json.Marshal(msg)
}

// Keys of the auth.TokenInfo.Extra map bindSession fills in.
const (
	extraIdentity  = "krill.identity"
	extraRequestID = "krill.request_id"
	// extraRequestDone is the Done channel of the HTTP request that carried
	// the call: a tool that waits ends with it (see requestScoped).
	extraRequestDone = "krill.request_done"
)

// bindSession turns the Identity RequireAPIToken resolved for this request
// into the SDK's per-request TokenInfo. UserID is the token id, so a session
// belongs to the one token that initialized it: the SDK compares it on every
// later request of the session and answers 403 on a mismatch. Binding to the
// token rather than to the user is the stricter choice — a user's read token
// cannot ride the session their write token opened either.
func bindSession(ctx context.Context, _ string, _ *http.Request) (*auth.TokenInfo, error) {
	id, ok := api.IdentityFrom(ctx)
	if !ok {
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenInfo{
		UserID: "token:" + strconv.FormatInt(id.TokenID, 10),
		Extra: map[string]any{
			extraIdentity:    id,
			extraRequestID:   middleware.GetReqID(ctx),
			extraRequestDone: ctx.Done(),
		},
	}, nil
}

// Handler returns the streamable-HTTP handler serving MCP sessions. It is
// built once in New and returned as-is on every call: a StreamableHTTPHandler
// owns the session table an incoming request's Mcp-Session-Id is looked up
// in, so mounting it at more than one route (e.g. "/mcp" and "/mcp/*") MUST
// share this exact instance — two separately constructed handlers would each
// hold their own session table, and a client's session started against one
// would silently fail to be found by the other.
func (s *Server) Handler() http.Handler { return s.handler }
