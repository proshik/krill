package mcpsrv

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

const updatePrefix = "krill_update_"

var updateTools = map[string]string{
	"status":    "Show Krill instance versions, updater phase and install/rollback blockers. Latest is cached.",
	"check":     "Refresh the instance release check (once per minute). installer_required blocks a binary-only install.",
	"install":   "Install exactly expected_tag, the checked latest release, and restart Krill. Use a fresh UUID id; retry only with the same id and tag. Admission is not success: reconnect and read krill_update_operation.",
	"rollback":  "Roll back the Krill instance to exactly expected_tag, the previous release, and restart. Use a fresh UUID id; retry only with the same id and tag. Reconnect and read krill_update_operation.",
	"operation": "Read an instance update or rollback by UUID id. Only confirmed proves startup for that operation. Unknown or an older server without this tool is inconclusive.",
}

func registerUpdateTools(srv *mcp.Server, svc *api.Updates) {
	for verb, description := range updateTools {
		name := updatePrefix + verb
		fields := api.UpdateFields(verb)
		props := map[string]any{}
		for _, field := range fields {
			props[field] = map[string]string{"type": "string"}
		}
		schema := map[string]any{"type": "object", "properties": props, "required": fields, "additionalProperties": false}
		srv.AddTool(&mcp.Tool{Name: name, Description: description + " Requires a live instance and organization admin with an operator token.", InputSchema: schema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return runAgentTool(ctx, req, name, verb != "status" && verb != "operation", func(ctx context.Context, id api.Identity) (any, error) {
				out, _, err := svc.Call(ctx, id, verb, req.Params.Arguments)
				return out, err
			}), nil
		})
	}
}
