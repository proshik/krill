package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

const AutoDeployBodyLimit = 4096

var (
	autoDeployRevisionPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	autoDeploySecretPattern     = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	ErrAutoDeployOutcomeUnknown = errors.New("auto-deploy outcome unknown; read auto-deploy status before taking further action; do not retry automatically")
	errAutoDeployStatus         = errors.New("could not verify auto-deploy status")
)

type AutoDeployState struct {
	AppID                int64  `json:"app_id"`
	Kind                 string `json:"kind"`
	Enabled              bool   `json:"enabled"`
	CredentialConfigured bool   `json:"credential_configured"`
	Revision             string `json:"revision"`
	Changed              *bool  `json:"changed,omitempty"`
}

type autoDeployIntent struct {
	Kind     string `json:"kind"`
	Enabled  bool   `json:"enabled"`
	Revision string `json:"expected_revision"`
	Confirm  bool   `json:"confirm"`
}

func validAutoDeployKind(kind string) bool {
	return kind == "github_push" || kind == "ci_deploy_hook"
}

func (s AutoDeployState) valid(id int64) bool {
	return s.AppID > 0 && (id == 0 || id == s.AppID) && validAutoDeployKind(s.Kind) && autoDeployRevisionPattern.MatchString(s.Revision)
}

func autoDeployID(ref string) (int64, error) {
	if strings.Contains(ref, "/") && WellFormedRef(ref) {
		return 0, nil
	}
	n, err := strconv.ParseInt(ref, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != ref {
		return 0, &UsageError{Err: errors.New("APP must be a positive decimal id or project/environment/app")}
	}
	return n, nil
}

func (c *Client) AppAutoDeploy(ctx context.Context, ref string) (AutoDeployState, error) {
	var out AutoDeployState
	id, err := autoDeployID(ref)
	if err != nil {
		return out, err
	}
	escaped, _ := escapeAppRef(ref)
	if err := c.autoDeployRequest(ctx, http.MethodGet, "/api/v1/apps/"+escaped+"/autodeploy", nil, &out); err != nil {
		return AutoDeployState{}, err
	}
	if !out.valid(id) || out.Changed != nil {
		return AutoDeployState{}, errAutoDeployStatus
	}
	return out, nil
}

func (c *Client) SetAppAutoDeploy(ctx context.Context, ref string, raw []byte) (AutoDeployState, error) {
	var out AutoDeployState
	var in autoDeployIntent
	if len(raw) > AutoDeployBodyLimit || !decodeLinkReply(raw, &in, true) || !validAutoDeployKind(in.Kind) || !autoDeployRevisionPattern.MatchString(in.Revision) || !in.Confirm {
		return out, &UsageError{Err: errors.New("expected kind, enabled, expected_revision and confirm:true in one JSON object on stdin")}
	}
	id, err := autoDeployID(ref)
	if err != nil {
		return out, err
	}
	if id == 0 {
		state, err := c.AppAutoDeploy(ctx, ref)
		if err != nil {
			return out, err
		}
		if state.Revision != in.Revision || state.Kind != in.Kind {
			return out, &APIError{HTTPStatus: http.StatusConflict, Code: "conflict", Message: "auto-deploy status changed; read it again before writing"}
		}
		id = state.AppID
	}
	path := "/api/v1/apps/" + strconv.FormatInt(id, 10) + "/autodeploy"
	if err := c.autoDeployRequest(ctx, http.MethodPut, path, raw, &out); err != nil {
		return AutoDeployState{}, err
	}
	if !out.valid(id) || out.Changed == nil || *out.Changed != (out.Revision != in.Revision) || out.Kind != in.Kind || out.Enabled != in.Enabled || out.Enabled && !out.CredentialConfigured {
		return AutoDeployState{}, ErrAutoDeployOutcomeUnknown
	}
	return out, nil
}

func (c *Client) SetAutoDeployCredential(ctx context.Context, state AutoDeployState, value []byte) error {
	if err := c.requireProtectedInput(); err != nil {
		return err
	}
	if !state.valid(state.AppID) || state.Changed != nil || state.Enabled || !autoDeploySecretPattern.Match(value) {
		return errors.New("expected a disabled hook and a credential of exactly 64 hexadecimal characters")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	in := struct {
		Kind         string `json:"kind"`
		Revision     string `json:"expected_revision"`
		Confirm      bool   `json:"confirm"`
		ChannelReady bool   `json:"secure_channel_ready"`
		Secret       string `json:"secret"`
	}{state.Kind, state.Revision, true, true, string(value)}
	raw, err := json.Marshal(in)
	if err != nil {
		return errors.New("could not encode protected request")
	}
	defer clear(raw)
	var out AutoDeployState
	path := "/api/v1/apps/" + strconv.FormatInt(state.AppID, 10) + "/autodeploy-secret"
	if err := c.autoDeployRequest(ctx, http.MethodPut, path, raw, &out); err != nil {
		return err
	}
	if !out.valid(state.AppID) || out.Changed == nil || !*out.Changed || out.Kind != state.Kind || out.Revision == state.Revision || out.Enabled || !out.CredentialConfigured || bytes.Equal([]byte(out.Revision), value) {
		return ErrAutoDeployOutcomeUnknown
	}
	return nil
}

func (c *Client) autoDeployRequest(ctx context.Context, method, path string, raw []byte, out *AutoDeployState) error {
	var body io.Reader
	if len(raw) > 0 {
		body = strings.NewReader(string(raw))
	}
	request, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return errors.New("could not construct auto-deploy request")
	}
	write := method == http.MethodPut
	failure := errAutoDeployStatus
	if write {
		failure = ErrAutoDeployOutcomeUnknown
		request.GetBody = nil
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.hc.Do(request)
	if err != nil {
		return failure
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		if !linkDefiniteRefusal(response.StatusCode) {
			return failure
		}
		return &APIError{HTTPStatus: response.StatusCode, Code: "auto_deploy_refused", Message: fmt.Sprintf("auto-deploy request refused (HTTP %d); check access and read status before sending another write", response.StatusCode)}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, AutoDeployBodyLimit+1))
	defer clear(data)
	if err != nil || len(data) > AutoDeployBodyLimit || !decodeLinkReply(data, out, true) {
		return failure
	}
	return nil
}
