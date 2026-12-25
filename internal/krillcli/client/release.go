package client

import (
	"context"
	"net/http"
)

type RollbackAccepted struct {
	Accepted
	SourceDeploymentID int64  `json:"source_deployment_id"`
	Scope              string `json:"scope"`
}

func (c *Client) ApplySettings(ctx context.Context, ref string, latest int64) (Accepted, error) {
	var out Accepted
	body := map[string]int64{"expected_latest_deployment_id": latest}
	err := c.do(ctx, http.MethodPost, appPath(ref, "apply-settings"), body, &out)
	return out, err
}

func (c *Client) Rollback(ctx context.Context, ref string, source, latest int64) (RollbackAccepted, error) {
	var out RollbackAccepted
	body := map[string]int64{"expected_latest_deployment_id": latest, "source_deployment_id": source}
	err := c.do(ctx, http.MethodPost, appPath(ref, "rollback"), body, &out)
	return out, err
}
