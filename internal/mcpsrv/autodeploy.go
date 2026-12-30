package mcpsrv

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

func registerAutoDeployRead(s *api.Service, ctx context.Context, id api.Identity, raw json.RawMessage) (api.AutoDeployStatus, error) {
	return s.AppAutoDeploy(ctx, id, "", raw)
}

const toolSetAutoDeploy = "krill_set_app_autodeploy"

func registerSetAutoDeploy(srv *mcp.Server, s *api.Service) {
	srv.AddTool(&mcp.Tool{
		Name:        toolSetAutoDeploy,
		Description: "Enable or disable an existing auto-deploy hook. Operator, stock only. State the target, hook kind and effect; obtain approval before sending confirm:true. Never send a credential.",
		InputSchema: map[string]any{
			"type": "object", "additionalProperties": false,
			"required": []string{"app", "kind", "enabled", "expected_revision", "confirm"},
			"properties": map[string]any{
				"app": map[string]string{"type": "string"}, "kind": map[string]string{"type": "string"},
				"expected_revision": map[string]string{"type": "string"},
				"enabled":           map[string]string{"type": "boolean"}, "confirm": map[string]string{"type": "boolean"},
			},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return runAgentTool(ctx, req, toolSetAutoDeploy, true, func(ctx context.Context, id api.Identity) (api.AutoDeploySaved, error) {
			return s.SaveAppAutoDeploy(ctx, id, "", req.Params.Arguments, false, false)
		}), nil
	})
}
