package mcpsrv

import (
	"context"
	"log/slog"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

const (
	toolApplySettings = "krill_apply_settings"
	toolRollback      = "krill_rollback"
)

type applySettingsArgs struct {
	appRefArgs
	api.ApplySettingsInput
}

type rollbackArgs struct {
	appRefArgs
	api.RollbackInput
}

func registerApplySettings(srv *mcp.Server, svc *api.Service) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        toolApplySettings,
		Description: "Apply saved settings to a running app using its current pinned image: no tag pull or build. A configured predeploy command still runs. Requires the latest deployment attempt ID; reuse it unchanged on retry. Returns a deployment ID for krill_deployment_status. Unavailable while Link ingress owns the gateway.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in applySettingsArgs) (*mcp.CallToolResult, any, error) {
		ctx, id, errRes := callerIdentity(ctx, req)
		if errRes != nil {
			return errRes, nil, nil
		}
		ctx, cancel := requestScoped(ctx, req)
		defer cancel()
		res, err := svc.ApplySettings(ctx, id, in.App, in.ApplySettingsInput)
		if err != nil {
			return toolError(ctx, err), nil, nil
		}
		slog.InfoContext(ctx, "mcp apply settings queued", "app_ref", in.App, "deployment_id", res.DeploymentID, "token_id", id.TokenID, "request_id", middleware.GetReqID(ctx))
		return jsonResult(ctx, res), nil, nil
	})
}

func registerRollback(srv *mcp.Server, svc *api.Service) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        toolRollback,
		Description: "Roll out a confirmed historical deployment of this app by exact ID. Restores pinned image, runtime settings and historical environment, not routes, infrastructure, volume contents or database schema/data. Skips predeploy. Keep the latest-attempt precondition unchanged on retry. Returns a deployment ID for krill_deployment_status. Unavailable while Link ingress owns the gateway.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in rollbackArgs) (*mcp.CallToolResult, any, error) {
		ctx, id, errRes := callerIdentity(ctx, req)
		if errRes != nil {
			return errRes, nil, nil
		}
		ctx, cancel := requestScoped(ctx, req)
		defer cancel()
		res, err := svc.Rollback(ctx, id, in.App, in.RollbackInput)
		if err != nil {
			return toolError(ctx, err), nil, nil
		}
		slog.InfoContext(ctx, "mcp rollback queued", "app_ref", in.App, "deployment_id", res.DeploymentID, "source_deployment_id", res.SourceDeploymentID, "token_id", id.TokenID, "request_id", middleware.GetReqID(ctx))
		return jsonResult(ctx, res), nil, nil
	})
}
