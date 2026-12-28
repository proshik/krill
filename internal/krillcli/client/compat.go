package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// OldServerError says the server answered as a Krill that predates an
// operation this client asked for. It is reported instead of the server's
// own answer, which for an unknown operation is either a bare 404, a 400
// about an app reference nobody typed, or — for an ignored parameter — a
// plausible but wrong result.
type OldServerError struct {
	Op string
}

func (e *OldServerError) Error() string {
	return fmt.Sprintf("this Krill server is older than the release that added %s. Update Krill (Settings → Updates in the web UI) to use it", e.Op)
}

// NeedsExactRefs includes the names that legacy routers mistake for actions
// on the status request at the start of a CLI deploy.
func NeedsExactRefs(ref string) bool {
	switch ref[strings.LastIndexByte(ref, '/')+1:] {
	case "logs", "env", "deployments", "deploy", "rebuild", "reload", "stop":
		return true
	}
	_, needsExact := escapeAppRef(ref)
	return needsExact
}

func (c *Client) SupportsExactRefs(ctx context.Context) (bool, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/whoami", nil)
	if err != nil {
		return false, err
	}
	res, err := c.hc.Do(req)
	if err != nil {
		return false, errors.New("could not verify application path support")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false, &APIError{HTTPStatus: res.StatusCode, Code: http.StatusText(res.StatusCode), Message: "could not verify application path support"}
	}
	return res.Header.Get("Krill-App-References") == "exact", nil
}

func (c *Client) requireExactRefs(ctx context.Context) error {
	ok, err := c.SupportsExactRefs(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return &UsageError{Err: errors.New("server does not confirm exact path support; use the verified numeric application id")}
	}
	return nil
}

// WellFormedRef reports a numeric id or a project/environment/app path.
func WellFormedRef(ref string) bool {
	if _, err := strconv.ParseInt(ref, 10, 64); err == nil {
		return true
	}
	parts := strings.SplitN(ref, "/", 4)
	return len(parts) == 3 && parts[0] != "" && parts[1] != "" && parts[2] != "" && utf8.ValidString(ref) && !strings.ContainsRune(ref, 0)
}

// Only the old parser's complaint about an unrecognized suffix indicates
// an older server. A current server also returns 400 for ambiguous paths.
func (c *Client) refShaped(ctx context.Context, ref, verb, op string, query url.Values, out any) error {
	err := c.doApp(ctx, http.MethodGet, ref, verb, query, nil, out)
	var ae *APIError
	if errors.As(err, &ae) && ae.HTTPStatus == http.StatusBadRequest &&
		strings.Contains(ae.Message, "is neither a numeric id nor") &&
		strings.Contains(ae.Message, "/"+verb) {
		return &OldServerError{Op: op}
	}
	return err
}

// routeMissing turns the router's plain 404 on a route this client knows
// into OldServerError — but only once whoami shows the agent API is there at
// all: the same bare 404 is what every route answers when the API is
// switched off (KRILL_AGENT_API_ENABLED=false) or the base URL is wrong, and
// the CLI explains that case separately.
func (c *Client) routeMissing(ctx context.Context, err error, op string) error {
	var ae *APIError
	if !errors.As(err, &ae) || !isRouterNotFound(ae) {
		return err
	}
	who, werr := c.Whoami(ctx)
	if werr != nil {
		// whoami answering the router's 404 as well is the switched-off API
		// (or a wrong base URL), which the CLI explains from the original
		// error. Anything else — a rejected token, throttling, a dropped
		// link — is the more useful answer, with its own status and
		// Retry-After.
		var we *APIError
		if errors.As(werr, &we) && isRouterNotFound(we) {
			return err
		}
		return werr
	}
	if who.InstanceVersion() != "" {
		// A server new enough to report its instance has this route; the
		// 404 came from something between (a proxy that does not forward
		// it), not from an old release.
		return err
	}
	return &OldServerError{Op: op}
}

// isRouterNotFound is a 404 that did not come from an API handler: those
// always carry a JSON error envelope, the router's is plain text.
func isRouterNotFound(ae *APIError) bool {
	return ae.HTTPStatus == http.StatusNotFound && ae.Code == "http_404"
}

// requireDiagnostics refuses an operation whose parameters an older server
// would silently ignore. whoami's instance block arrived in the same release
// as those parameters, and a current server always fills its version.
func (c *Client) requireDiagnostics(ctx context.Context, op string) error {
	who, err := c.Whoami(ctx)
	if err != nil {
		return err
	}
	if who.InstanceVersion() == "" {
		return &OldServerError{Op: op}
	}
	return nil
}

// UsageError is an argument this client refuses before sending anything.
type UsageError struct{ Err error }

func (e *UsageError) Error() string { return e.Err.Error() }
func (e *UsageError) Unwrap() error { return e.Err }
