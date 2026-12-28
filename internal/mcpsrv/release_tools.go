package mcpsrv

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

const (
	toolApplySettings = "krill_apply_settings"
	toolRollback      = "krill_rollback"
)

func registerApplySettings(srv *mcp.Server, svc *api.Service) {
	addAppWrite(srv, toolApplySettings,
		"Apply saved settings to a running app using its current pinned image: no tag pull or build. A configured predeploy command still runs. Requires the latest deployment attempt ID; reuse it unchanged on retry. Returns a deployment ID for krill_deployment_status. Unavailable while Link ingress owns the gateway.",
		api.DecodeApplySettings, func(ctx context.Context, id api.Identity, in api.ApplySettingsRequest) (api.DeployAccepted, error) {
			return svc.ApplySettings(ctx, id, in.App, in.ApplySettingsInput)
		})
}

func registerRollback(srv *mcp.Server, svc *api.Service) {
	addAppWrite(srv, toolRollback,
		"Roll out a confirmed historical deployment of this app by exact ID. Restores pinned image, runtime settings and historical environment, not routes, infrastructure, volume contents or database schema/data. Skips predeploy. Keep the latest-attempt precondition unchanged on retry. Returns a deployment ID for krill_deployment_status. Unavailable while Link ingress owns the gateway.",
		api.DecodeRollback, func(ctx context.Context, id api.Identity, in api.RollbackRequest) (api.RollbackAccepted, error) {
			return svc.Rollback(ctx, id, in.App, in.RollbackInput)
		})
}
