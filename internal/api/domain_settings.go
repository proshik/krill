package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/proshik/krill/internal/hostshare"
)

type DomainSettingsResult struct {
	Saved       ConfigDomain `json:"saved"`
	PrimaryHost string       `json:"primary_host"`
	HostApps    int          `json:"host_apps"`
	Revision    string       `json:"revision"`
	Changed     bool         `json:"changed"`
	LabelSync   string       `json:"label_sync"`
	Route       string       `json:"route"`
}

type DomainChange struct {
	Host             string `json:"host"`
	ExpectedRevision string `json:"expected_revision"`
	Setting          string `json:"setting"`
	Value            bool   `json:"value"`
}

// Exact keys only: JSON's usual last-key-wins and case folding can silently
// change the target, precondition or desired value. Only MCP supplies app here.
func DecodeDomainChange(raw []byte, app *string) (DomainChange, error) {
	var in DomainChange
	invalid := Invalid("expected host, expected_revision, setting and a boolean value")
	if len(raw) > 4096 {
		return in, invalid
	}
	fields := map[string]any{"host": &in.Host, "expected_revision": &in.ExpectedRevision, "setting": &in.Setting, "value": &in.Value}
	if app != nil {
		fields["app"] = app
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return in, invalid
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return in, invalid
		}
		name, ok := key.(string)
		if !ok || fields[name] == nil {
			return in, invalid
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil || string(v) == "null" || json.Unmarshal(v, fields[name]) != nil {
			return in, invalid
		}
		delete(fields, name)
	}
	if _, err := dec.Token(); err != nil || len(fields) != 0 || dec.Decode(new(json.RawMessage)) != io.EOF {
		return in, invalid
	}
	return in, nil
}

type DomainSettingsBackend func(context.Context, int64, string, *DomainChange) (hostshare.EditResult, string, error)

func (s *Service) SetDomainSettings(fn DomainSettingsBackend) { s.domainSettings = fn }
func (s *Service) SetDomainWriteLock(fn func(context.Context) (func(), error)) {
	s.domainWriteLock = fn
}

func (s *Service) DomainSettings(ctx context.Context, id Identity, ref, host string) (DomainSettingsResult, error) {
	return s.accessDomain(ctx, id, ref, host, nil)
}

func (s *Service) SetDomain(ctx context.Context, id Identity, ref string, in DomainChange) (DomainSettingsResult, error) {
	if err := requireWrite(id); err != nil {
		return DomainSettingsResult{}, err
	}
	if in.ExpectedRevision == "" {
		return DomainSettingsResult{}, Invalid("expected_revision is required")
	}
	switch in.Setting {
	case hostshare.HostTLS, hostshare.Exposure, hostshare.Redirect:
	case hostshare.Primary:
		if !in.Value {
			return DomainSettingsResult{}, Invalid("select another primary with primary=true")
		}
	default:
		return DomainSettingsResult{}, Invalid("setting must be host_tls, exposed, redirect_to_primary or primary")
	}
	return s.accessDomain(ctx, id, ref, in.Host, &in)
}

func (s *Service) accessDomain(ctx context.Context, id Identity, ref, host string, in *DomainChange) (DomainSettingsResult, error) {
	var out DomainSettingsResult
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	app, err := s.lookupApp(ctx, id, ref, true)
	if err != nil {
		return out, err
	}
	if s.ingressRead != nil || s.ingressDeploy != nil {
		return out, &Error{Code: CodeIngressLocked, Message: IngressGatewayLockedMessage}
	}
	if s.domainSettings == nil {
		return out, Unavailable("domain settings are unavailable")
	}
	if in != nil && s.domainWriteLock != nil {
		release, err := s.domainWriteLock(ctx)
		if err != nil {
			return out, &Error{Code: CodeIngressLocked, Message: "gateway ownership could not be verified; inspect ingress status"}
		}
		defer release()
	}
	result, sync, err := s.domainSettings(ctx, app.ID, host, in)
	if err != nil {
		return out, err
	}
	return DomainSettingsResult{
		Saved: configDomain(result.Domain), PrimaryHost: result.PrimaryHost,
		HostApps: result.HostApps, Revision: result.Revision,
		Changed: result.Changed, LabelSync: sync, Route: "unverified",
	}, nil
}
