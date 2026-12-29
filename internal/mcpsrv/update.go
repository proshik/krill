package mcpsrv

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

const updatePrefix = "krill_update_"

func updateTool(svc *api.Updates, verb, description string) toolRegistration {
	name := updatePrefix + verb
	return toolRegistration{name, func(srv *mcp.Server, _ *api.Service) {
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
	}}
}
