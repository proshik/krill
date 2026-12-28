package mcpsrv

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

type placementArgs struct {
	runtimeArgs
	api.PlacementChange
}

func placementTool[T any](name, description string, write bool) toolRegistration {
	return toolRegistration{name, func(srv *mcp.Server, svc *api.Service) {
		schema, err := jsonschema.For[T](nil)
		if err != nil {
			panic(err)
		}
		call := svc.AppPlacement
		if write {
			call = svc.SavePlacement
		}
		srv.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: schema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return runAgentTool(ctx, req, name, write, func(ctx context.Context, id api.Identity) (api.PlacementResult, error) {
				return call(ctx, id, "", req.Params.Arguments)
			}), nil
		})
	}}
}
