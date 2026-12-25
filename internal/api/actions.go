package api

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/envtext"
	"github.com/proshik/krill/internal/webhook"
)

// DeployAccepted is the response to Deploy/Rebuild: the operation is
// asynchronous, so both return immediately with the id of the deployment they
// just queued rather than blocking until the build/pull and rolling update
// converge (which can take minutes). Callers poll DeploymentStatus.
type DeployAccepted struct {
	DeploymentID int64  `json:"deployment_id"`
	Status       string `json:"status"`
}

// envKeyRe is the accepted shape of an env var name: a shell-safe identifier,
// matching what the web UI's own env editor already requires.
var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Deploy triggers a new deployment of ref. When tag is non-empty the
// application's image is retagged first — that only makes sense for a
// source_type=image app (a dockerfile app has no image/tag of its own to
// move; its source is a git ref, and the operation that rebuilds it is
// Rebuild). Deploy never waits for convergence: it enqueues the job and
// returns the new deployment id immediately, so an agent calling this
// synchronously mid-build can poll DeploymentStatus instead of blocking for
// however long the build takes.
func (s *Service) Deploy(ctx context.Context, id Identity, ref, tag string) (DeployAccepted, error) {
	// requireWrite must run before resolveApp: resolving first would let a
	// read-only token distinguish "app not found" from "app found but
	// forbidden" and enumerate the org's applications through that difference.
	if err := requireWrite(id); err != nil {
		return DeployAccepted{}, err
	}
	app, err := s.resolveApp(ctx, id, ref)
	if err != nil {
		return DeployAccepted{}, err
	}

	if tag != "" && app.SourceType != "image" {
		return DeployAccepted{}, Invalid("tag applies to image apps only; this is a dockerfile app — use rebuild to build a new image from source")
	}
	// Validate the tag with the same rule the CI deploy-hook applies to its
	// ?tag= parameter (webhook.ValidTag): an LLM caller is exactly the client
	// likely to send "v1.2.3 " with a stray space, or a whole image reference
	// like "ghcr.io/acme/bot:v1" where only the tag belongs. Both must be
	// refused BEFORE the write, because the damage here is persistent: the row
	// would keep a broken image reference that every later deployment reuses —
	// including a human pressing Deploy in the web UI — and this API offers no
	// way to put the old tag back.
	if tag != "" && !webhook.ValidTag(tag) {
		return DeployAccepted{}, Invalid(fmt.Sprintf("invalid image tag %q: a tag is the part after the colon (e.g. \"v1.2.3\", \"latest\"), at most 128 characters of letters, digits, '.', '_' and '-' — not a full image reference and with no spaces", tag))
	}

	if s.ingressDeploy != nil {
		deployID, err := s.ingressDeploy(ctx, app, tag)
		if err != nil {
			return DeployAccepted{}, err
		}
		return DeployAccepted{DeploymentID: deployID, Status: "running"}, nil
	}
	if s.dep == nil {
		return DeployAccepted{}, fmt.Errorf("deploy: no deployer configured")
	}

	// The tag travels with the deploy job and reaches the application row only
	// once the deployer has accepted the job. A refused deploy — one already in
	// flight, the organization at its limit, a full queue — therefore leaves the
	// app's tag untouched, and a deploy already queued cannot ship this one.
	var deployID int64
	var qerr error
	if tag != "" {
		deployID, qerr = s.dep.EnqueueImageErr(app.ID, deploy.TriggerAPI, app.Image, tag)
	} else {
		deployID, qerr = s.dep.EnqueueErr(app.ID, deploy.TriggerAPI)
	}
	if qerr != nil {
		return DeployAccepted{}, refusal("deploy", qerr)
	}
	return DeployAccepted{DeploymentID: deployID, Status: "running"}, nil
}

// Rebuild forces a from-scratch build (docker build --no-cache) of a
// source_type=dockerfile app. It makes no sense for an image app, which has
// no source to rebuild from — the equivalent operation there is Deploy with a
// new tag. Like Deploy, it is asynchronous: it enqueues and returns the new
// deployment id without waiting for the build to finish.
func (s *Service) Rebuild(ctx context.Context, id Identity, ref string) (DeployAccepted, error) {
	if err := requireWrite(id); err != nil {
		return DeployAccepted{}, err
	}
	app, err := s.resolveApp(ctx, id, ref)
	if err != nil {
		return DeployAccepted{}, err
	}
	if app.SourceType != "dockerfile" {
		return DeployAccepted{}, Invalid("rebuild applies to dockerfile apps only; this is an image app — use deploy with a tag to move it to a new image")
	}

	if s.dep == nil {
		return DeployAccepted{}, fmt.Errorf("rebuild: no deployer configured")
	}
	deployID, qerr := s.dep.EnqueueRebuildErr(app.ID, deploy.TriggerAPI)
	if qerr != nil {
		return DeployAccepted{}, refusal("rebuild", qerr)
	}
	return DeployAccepted{DeploymentID: deployID, Status: "running"}, nil
}

// ReloadResult is the response to Reload. A running app is restarted in place
// (Action "restart", Status "ok"); a stopped one is deployed instead (Action
// "deploy", Status "running", with the deployment id to poll).
type ReloadResult struct {
	Action       string `json:"action"`
	Status       string `json:"status"`
	DeploymentID int64  `json:"deployment_id,omitempty"`
}

// Reload force-restarts the application's current tasks in place — same
// image, same config, no rebuild and no pull. Useful when a linked resource
// changed (e.g. a DNS-resolved dependency) and the running process just needs
// a bounce.
//
// An app that is stopped (zero replicas) or was never deployed is deployed
// instead. A restart would bring it back on the service spec it was stopped
// with, which after the organization network migration is the shared network,
// away from its databases; a deploy rebuilds the spec from the current config.
func (s *Service) Reload(ctx context.Context, id Identity, ref string) (ReloadResult, error) {
	if err := requireWrite(id); err != nil {
		return ReloadResult{}, err
	}
	app, err := s.resolveApp(ctx, id, ref)
	if err != nil {
		return ReloadResult{}, err
	}
	if s.engine == nil {
		return ReloadResult{}, fmt.Errorf("reload: no docker engine configured")
	}
	st, err := s.engine.ServiceState(ctx, docker.ServiceName(app.ID))
	if err != nil {
		return ReloadResult{}, fmt.Errorf("reload: service state: %w", err)
	}
	if !st.Found || st.Desired == 0 {
		if s.dep == nil {
			return ReloadResult{}, fmt.Errorf("reload: the app is stopped and no deployer is configured")
		}
		deployID, qerr := s.dep.EnqueueErr(app.ID, deploy.TriggerAPI)
		if qerr != nil {
			return ReloadResult{}, refusal("reload", qerr)
		}
		return ReloadResult{Action: "deploy", Status: "running", DeploymentID: deployID}, nil
	}
	if err := s.engine.ServiceRestart(ctx, docker.ServiceName(app.ID)); err != nil {
		return ReloadResult{}, fmt.Errorf("reload: service restart: %w", err)
	}
	return ReloadResult{Action: "restart", Status: "ok"}, nil
}

// Stop scales the application's service to zero replicas and marks the app
// idle. The service definition and its history are untouched — Deploy brings
// it back up. A deploy of the app that has not applied its service spec yet is
// cancelled first, exactly as the UI's Stop does (deploy.Deployer.StopApp).
func (s *Service) Stop(ctx context.Context, id Identity, ref string) error {
	if err := requireWrite(id); err != nil {
		return err
	}
	app, err := s.resolveApp(ctx, id, ref)
	if err != nil {
		return err
	}
	if s.engine == nil {
		return fmt.Errorf("stop: no docker engine configured")
	}
	scale := func(ctx context.Context) error {
		return s.engine.ServiceScale(ctx, docker.ServiceName(app.ID), 0)
	}
	if s.dep != nil {
		_, err = s.dep.StopApp(ctx, app.ID, s.actorName(ctx, id), scale)
	} else {
		err = scale(ctx)
	}
	if err != nil {
		return fmt.Errorf("stop: service scale: %w", err)
	}
	if err := s.q.UpdateApplicationStatus(ctx, db.UpdateApplicationStatusParams{ID: app.ID, Status: deploy.StatusIdle}); err != nil {
		return fmt.Errorf("stop: record the app stopped: %w", err)
	}
	return nil
}

// actorName names the token's owner in deploy logs and deployment errors.
func (s *Service) actorName(ctx context.Context, id Identity) string {
	u, err := s.q.GetUserByID(ctx, id.UserID)
	if err != nil || u.Email == "" {
		return fmt.Sprintf("user %d (API token %d)", id.UserID, id.TokenID)
	}
	return fmt.Sprintf("%s (API token %d)", u.Email, id.TokenID)
}

// inFlightConflict reports a deploy that cannot start because one is already
// running for the app. The deployer enforces the cap itself; this turns its
// bare rejection into an answer the caller can act on instead of the generic
// "could not enqueue", which would send an agent into exactly the retry loop
// the cap exists to stop.
func (s *Service) inFlightConflict(ctx context.Context, appID int64, op string) error {
	n, err := s.q.CountRunningDeploymentsByApplication(ctx, appID)
	if err != nil {
		// Reporting "no conflict" on a failed read is the wrong default for
		// the pre-retag call: it would let an unreadable database wave through
		// exactly the persistent retag the check exists to prevent. Fail
		// closed — the caller retries, and a retry costs nothing.
		return fmt.Errorf("%s: could not check for a deployment already in progress: %w", op, err)
	}
	if n == 0 {
		return nil
	}
	return Conflict(op + ": a deployment for this application is already in progress; poll krill_deployment_status and start another once it finishes")
}

// editEnvLine makes a single targeted edit to raw env_text and returns the
// resulting text: it finds the line whose key matches, replaces just its
// value, deletes the line entirely when remove is true, or appends a new
// "key=value" line at the end when the key is not present yet — every other
// line (order, comments, blank lines, other keys) passes through unchanged.
//
// env_text is the single source of truth for an app's environment (the old
// JSONB map column was dropped for exactly this reason: parsing the whole
// file into a map and writing it back out would silently discard the user's
// comments and reordering, and would clobber any concurrent edit made through
// the web UI). A key that appears more than once in the existing text is
// already an inconsistent file — refuse to guess which occurrence was meant
// and let the caller resolve it directly instead.
func editEnvLine(text, key, value string, remove bool) (string, error) {
	lines := strings.Split(text, "\n")
	// A genuinely empty file splits into one empty-string element; drop it so
	// appending the first key doesn't leave a stray leading blank line.
	if len(lines) == 1 && lines[0] == "" {
		lines = lines[:0]
	}

	// envtext.KeyOf is the same predicate the deploy path uses to decide what a
	// variable line is, so an edit here cannot disagree with what the container
	// will actually receive.
	matchIdx := -1
	matches := 0
	for i, line := range lines {
		k, ok := envtext.KeyOf(line)
		if !ok {
			continue
		}
		if k == key {
			matches++
			matchIdx = i
		}
	}
	if matches > 1 {
		return "", Conflict(fmt.Sprintf("key %q appears more than once in env_text; edit the file directly to resolve the duplicate before setting it through the API", key))
	}

	switch {
	case remove:
		if matchIdx >= 0 {
			lines = append(lines[:matchIdx], lines[matchIdx+1:]...)
		}
	case matchIdx >= 0:
		lines[matchIdx] = key + "=" + value
	default:
		lines = append(lines, key+"="+value)
	}
	return strings.Join(lines, "\n"), nil
}

// SetEnv makes a single targeted edit to an application's environment: set
// (or add) one key's value, or remove one key, without touching any other
// line of env_text. See editEnvLine for why this must be a line-level edit
// rather than a round-trip through a parsed map.
//
// The edit is persisted only — the running container keeps the OLD value
// until the app is deployed again (env vars are baked into the Swarm service
// spec at deploy time). Callers that need the change live must follow with
// stock Deploy. Fixed-ingress Deploy preserves the running environment. This
// deliberately does NOT redeploy on its own: a write that
// silently restarts a production service would be the worse surprise, and it
// would make setting three variables cost three rolling updates.
func (s *Service) SetEnv(ctx context.Context, id Identity, ref, key, value string, remove bool) error {
	if err := requireWrite(id); err != nil {
		return err
	}
	app, err := s.resolveApp(ctx, id, ref)
	if err != nil {
		return err
	}
	if !envKeyRe.MatchString(key) {
		return Invalid(fmt.Sprintf("invalid env key %q: must match %s", key, envKeyRe.String()))
	}
	// The value is appended verbatim to a KEY=VALUE line, so a newline in it
	// would not store a multi-line value — it would inject extra LINES into
	// env_text. deploy.parseEnvText would then read the first line as this
	// key and every following line as a separate (bogus) variable, and if one
	// of those repeats an existing key the file becomes a duplicate that both
	// editEnvLine (Conflict) and the web UI's saveEnv refuse to touch until a
	// human hand-edits it. Multi-line secrets (PEM keys, service-account JSON)
	// are an ordinary thing for an agent to try, so refuse them explicitly
	// instead of silently corrupting the file. remove ignores value entirely.
	if !remove && strings.ContainsAny(value, "\n\r") {
		return Invalid(fmt.Sprintf("invalid value for env key %q: must be a single line (no newline or carriage return) — this operation changes exactly one KEY=VALUE line; for a multi-line value such as a PEM key, store it encoded (e.g. base64) on one line", key))
	}

	if !remove && app.MetricsEnabled && key == app.MetricsTokenEnv {
		return Conflict(fmt.Sprintf("%s is the app's metrics token variable; rename it on the Metrics tab or pick another key", key))
	}
	newText, err := editEnvLine(app.EnvText, key, value, remove)
	if err != nil {
		return err
	}
	// An older binary can remove a key without pruning its classification. New
	// API keys must stay secret even if stale metadata still names that key.
	publicKeys := envtext.PublicKeys(app.EnvText, app.EnvPublicKeys)
	if err := s.q.UpdateApplicationEnvClassified(ctx, db.UpdateApplicationEnvClassifiedParams{
		ID: app.ID, EnvText: newText, EnvPublicKeys: envtext.PublicKeys(newText, publicKeys),
	}); err != nil {
		return fmt.Errorf("set env: update: %w", err)
	}
	return nil
}

// refusal maps a deploy the deployer did not accept onto an API error: the
// app's own deployment in progress is a conflict; a full queue, the
// organization's limit or a shutdown is "unavailable" (retry as is); a store
// failure is internal. No refusal creates a deployment or changes the app.
func refusal(op string, err error) error {
	switch {
	case errors.Is(err, deploy.ErrDeployInFlight):
		return Conflict(op + ": a deployment for this application is already in progress; poll krill_deployment_status and start another once it finishes")
	case errors.Is(err, deploy.ErrOrgDeployLimit):
		return Unavailable(op + ": the organization already has as many deployments in progress as it may; retry once one of them finishes")
	case errors.Is(err, deploy.ErrQueueFull):
		return Unavailable(op + ": the deploy queue is full; retry in a few minutes")
	case errors.Is(err, deploy.ErrDeployerStopped):
		return Unavailable(op + ": Krill is shutting down; retry once it is back")
	}
	return fmt.Errorf("%s: could not enqueue a deployment: %w", op, err)
}
