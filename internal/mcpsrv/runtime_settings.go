package mcpsrv

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

type runtimeArgs struct {
	appRefArgs
	ExpectedRevision string `json:"expected_revision"`
}

type volumeArgs struct {
	runtimeArgs
	api.VolumeChange
}
type portArgs struct {
	runtimeArgs
	api.PortChange
}
type healthArgs struct {
	runtimeArgs
	api.HealthChange
}
type batchArgs struct {
	runtimeArgs
	api.EnvBatch
}

func runtimeTool[T any](name, section, description string) toolRegistration {
	return toolRegistration{name, func(srv *mcp.Server, svc *api.Service) {
		schema, err := jsonschema.For[T](nil)
		if err != nil {
			panic(err)
		}
		tool := &mcp.Tool{Name: name, InputSchema: schema, Description: description + " Draft only, no deploy. Use expected_revision from krill_app_config. Never refresh automatically after a conflict."}
		srv.AddTool(tool, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return runAgentTool(ctx, req, name, true, func(ctx context.Context, id api.Identity) (api.RuntimeSaved, error) {
				return svc.SaveRuntime(ctx, id, "", section, req.Params.Arguments)
			}), nil
		})
	}}
}
