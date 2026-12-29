package mcpsrv

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

const toolMonitoring = "krill_monitoring"

func registerMonitoring(srv *mcp.Server, svc *api.Service) {
	schema, err := jsonschema.For[api.MonitoringInput](nil)
	if err != nil {
		panic(err)
	}
	srv.AddTool(&mcp.Tool{
		Name: toolMonitoring, InputSchema: schema,
		Description: "Read stored CPU (100% per core) and memory bytes by node and service group across all tenants. Omit range for a summary. Null means missing, not zero. Requires an operator token with live organization and instance admin rights.",
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return runAgentTool(ctx, req, toolMonitoring, false, func(ctx context.Context, id api.Identity) (api.MonitoringReport, error) {
			in, err := api.DecodeMonitoringInput(req.Params.Arguments)
			if err != nil {
				return api.MonitoringReport{}, err
			}
			return svc.Monitoring(ctx, id, in)
		}), nil
	})
}

func diagnosticTools() []toolRegistration {
	return []toolRegistration{
		{toolMonitoring, registerMonitoring},
		{toolAppStatus, registerAppStatus},
		{toolAppLogs, registerAppLogs},
		{toolListEnv, registerListEnv},
		{toolDeployments, registerDeployments},
		{toolDeploymentStatus, registerDeploymentStatus},
	}
}
