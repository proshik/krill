package api

import (
	"errors"
	"fmt"
	"strings"
)

// REST supplies the target in the path. Only MCP includes it in the object.
type AppAction struct {
	App string `json:"app" jsonschema:"application reference: numeric id or project/environment/app path"`
}

type DeployRequest struct {
	AppAction
	Tag string `json:"tag,omitempty" jsonschema:"new image tag; image apps only"`
}

type SetEnvRequest struct {
	AppAction
	Key    string `json:"key"`
	Value  string `json:"value,omitempty" jsonschema:"explicit single-line value, including an empty string; omit for removal"`
	Remove bool   `json:"remove,omitempty" jsonschema:"true to delete the variable instead of setting it"`
}

type ApplySettingsRequest struct {
	AppAction
	ApplySettingsInput
}

type RollbackRequest struct {
	AppAction
	RollbackInput
}

func (a AppAction) AppRef() string { return a.App }

func (a *AppAction) decode(ref string, raw []byte, fields map[string]any) bool {
	a.App = ref
	if ref == "" {
		fields["app"] = &a.App
	} else if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	return len(raw) <= RuntimeBodyLimit && validRuntimeUnicode(raw) && exactObject(raw, fields) && a.App != ""
}

func DecodeAppAction(ref string, raw []byte) (AppAction, error) {
	var in AppAction
	if !in.decode(ref, raw, map[string]any{}) {
		return AppAction{}, Invalid("expected only the application reference")
	}
	return in, nil
}

func DecodeDeploy(ref string, raw []byte) (DeployRequest, error) {
	var in DeployRequest
	if !in.decode(ref, raw, map[string]any{"tag": &in.Tag}) {
		return DeployRequest{}, Invalid("expected an optional string tag")
	}
	return in, nil
}

func DecodeSetEnv(ref string, raw []byte) (SetEnvRequest, error) {
	var in SetEnvRequest
	fields := map[string]any{"key": &in.Key, "value": &in.Value, "remove": &in.Remove}
	valid := in.decode(ref, raw, fields)
	// exactObject removes each present field, even when its value is "".
	_, valueMissing := fields["value"]
	if !valid || !envKeyRe.MatchString(in.Key) || in.Remove != valueMissing {
		return SetEnvRequest{}, Invalid("expected an env key and either a string value or remove:true")
	}
	if strings.ContainsAny(in.Value, "\r\n\x00") {
		return SetEnvRequest{}, Invalid("env values must be a single line without NUL; encode multi-line values first")
	}
	return in, nil
}

func DecodeApplySettings(ref string, raw []byte) (ApplySettingsRequest, error) {
	var in ApplySettingsRequest
	fields := map[string]any{"expected_latest_deployment_id": &in.ExpectedLatestDeploymentID}
	if !in.decode(ref, raw, fields) || in.ExpectedLatestDeploymentID == nil || *in.ExpectedLatestDeploymentID < 0 {
		return ApplySettingsRequest{}, Invalid("expected a non-negative integer expected_latest_deployment_id")
	}
	return in, nil
}

func DecodeRollback(ref string, raw []byte) (RollbackRequest, error) {
	var in RollbackRequest
	fields := map[string]any{"expected_latest_deployment_id": &in.ExpectedLatestDeploymentID, "source_deployment_id": &in.SourceDeploymentID}
	if !in.decode(ref, raw, fields) || in.ExpectedLatestDeploymentID == nil || *in.ExpectedLatestDeploymentID < 0 || in.SourceDeploymentID <= 0 {
		return RollbackRequest{}, Invalid("expected a non-negative integer expected_latest_deployment_id and a positive integer source_deployment_id")
	}
	return in, nil
}

// Adapters check before consuming input; the service checks again before lookup.
func CheckAppWriteAccess(id Identity) error { return requireWrite(id) }

// Engine and database diagnostics can quote secrets even on a valid request.
func AppWriteError(err error) error {
	if public, ok := errors.AsType[*Error](err); ok {
		return public
	}
	return fmt.Errorf("application write failed (%T)", err)
}
