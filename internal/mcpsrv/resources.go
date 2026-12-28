package mcpsrv

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

const toolSetResources = "krill_set_resources"

func registerSetResources(srv *mcp.Server, svc *api.Service) {
	type args struct {
		runtimeArgs
		api.ResourceChange
	}
	schema, err := jsonschema.For[args](nil)
	if err != nil {
		panic(err)
	}
	srv.AddTool(&mcp.Tool{
		Name: toolSetResources, InputSchema: schema,
		Description: "Operator in this organization: save a draft only, no deploy. Send expected_revision from krill_app_config and at least one of memory_limit (e.g. 256m, min 6 MiB), cpu_limit (e.g. 0.5 as a string, min 0.01), replicas (1-20), restart_condition (any/on-failure/none), restart_max_attempts (0-2147483647). Empty limit string restores inheritance; omit to preserve. Inspect config after saving; never auto-refresh on conflict.",
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return runAgentTool(ctx, req, toolSetResources, true, func(ctx context.Context, id api.Identity) (api.RuntimeSaved, error) {
			return svc.SaveResources(ctx, id, "", req.Params.Arguments)
		}), nil
	})
}
