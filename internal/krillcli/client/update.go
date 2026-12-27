package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const updatesPath = "/api/v1/updates"

type UpdateStatus struct {
	Current         string `json:"current"`
	Latest          string `json:"latest"`
	Available       bool   `json:"available"`
	Previous        string `json:"previous"`
	Phase           string `json:"phase"`
	Target          string `json:"target,omitempty"`
	Check           string `json:"check"`
	InstallBlocked  string `json:"install_blocked,omitempty"`
	RollbackBlocked string `json:"rollback_blocked,omitempty"`
	Busy            string `json:"busy,omitempty"`
}

type UpdateOperation struct {
	ID     string `json:"id"`
	Action string `json:"action"`
	From   string `json:"from"`
	To     string `json:"to"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

func (c *Client) UpdateStatus(ctx context.Context, check bool) (UpdateStatus, error) {
	var out UpdateStatus
	method, path := http.MethodGet, updatesPath
	if check {
		method, path = http.MethodPost, updatesPath+"/check"
	}
	if err := c.doLong(ctx, 40*time.Second, method, path, nil, &out); err != nil {
		return UpdateStatus{}, updateError(err)
	}
	if out.Current == "" || out.Phase == "" || out.Check == "" {
		return UpdateStatus{}, errors.New("missing instance update status")
	}
	return out, nil
}

func (c *Client) UpdateOperation(ctx context.Context, verb, id, tag string) (UpdateOperation, error) {
	var out UpdateOperation
	var in map[string]string
	method, path := http.MethodGet, updatesPath+"/operations/"+url.PathEscape(id)
	switch verb {
	case "install", "rollback":
		method, path = http.MethodPost, updatesPath+"/"+verb
		in = map[string]string{"id": id, "expected_tag": tag}
	case "operation":
	default:
		return out, errors.New("unknown update action")
	}
	var err error
	if method == http.MethodGet {
		err = c.do(ctx, method, path, nil, &out)
	} else {
		err = c.doLong(ctx, 40*time.Second, method, path, in, &out)
	}
	if err != nil {
		return UpdateOperation{}, updateError(err)
	}
	if out.ID == "" || out.ID != strings.ToLower(id) || out.From == "" || out.To == "" || (out.Action != "install" && out.Action != "rollback") || (verb != "operation" && (out.Action != verb || out.To != tag)) {
		return UpdateOperation{}, errors.New("server did not identify this update operation")
	}
	switch out.Status {
	case "running", "confirmed", "failed", "reverted", "interrupted", "unknown":
		return out, nil
	}
	return UpdateOperation{}, errors.New("unrecognized update result")
}

func updateError(err error) error {
	var ae *APIError
	if !errors.As(err, &ae) {
		return errors.New("cannot read instance update response")
	}
	msg := http.StatusText(ae.HTTPStatus)
	if ae.IsNotFound() {
		msg = "update operation or endpoint unavailable; check server version and ingress mode"
	}
	switch ae.Message {
	case "installer_required", "check_throttled", "check_failed", "not_newer", "busy", "snapshot_failed", "target_changed", "unsupported", "update_running", "pending", "no_previous", "id_conflict", "no_release":
		msg = ae.Message
	}
	return &APIError{Code: "update", Message: msg, HTTPStatus: ae.HTTPStatus, RetryAfter: ae.RetryAfter}
}
