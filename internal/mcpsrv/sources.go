package mcpsrv

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

func sourceTool[Out any](name, description string, writes bool, required []string, optional []string,
	call func(*api.Service, context.Context, api.Identity, json.RawMessage) (Out, error)) toolRegistration {
	return toolRegistration{name, func(srv *mcp.Server, svc *api.Service) {
		props := map[string]any{}
		for _, fields := range [][]string{required, optional} {
			for _, field := range fields {
				typ := "string"
				switch field {
				case "port", "environment_id":
					typ = "integer"
				case "confirm":
					typ = "boolean"
				}
				props[field] = map[string]string{"type": typ}
			}
		}
		schema := map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
		srv.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: schema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return runAgentTool(ctx, req, name, writes, func(ctx context.Context, id api.Identity) (Out, error) {
				return call(svc, ctx, id, req.Params.Arguments)
			}), nil
		})
	}}
}

func registerSourceRead(s *api.Service, ctx context.Context, id api.Identity, raw json.RawMessage) (api.AppSourceResult, error) {
	return s.AppSource(ctx, id, "", raw)
}

func registerSourceSave(s *api.Service, ctx context.Context, id api.Identity, raw json.RawMessage) (api.SourceSaved, error) {
	return s.SaveAppSource(ctx, id, "", raw)
}

func registerGitAppCreate(s *api.Service, ctx context.Context, id api.Identity, raw json.RawMessage) (api.GitAppCreated, error) {
	return s.CreateGitApp(ctx, id, 0, raw)
}
