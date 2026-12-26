package mcpsrv

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

const (
	toolDomainSettings = "krill_domain_settings"
	toolSetDomain      = "krill_set_domain"
)

type domainSettingsArgs struct {
	appRefArgs
	Host string `json:"host"`
}

func registerDomainSettings(srv *mcp.Server, svc *api.Service) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        toolDomainSettings,
		Description: "Read one existing app host's saved domain settings, primary host, host_apps count and revision. Use the exact host from app config, including case. This does not check live routing.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in domainSettingsArgs) (*mcp.CallToolResult, any, error) {
		return runAgentTool(ctx, req, toolDomainSettings, false, func(ctx context.Context, id api.Identity) (api.DomainSettingsResult, error) {
			return svc.DomainSettings(ctx, id, in.App, in.Host)
		}), nil, nil
	})
}

func registerSetDomain(srv *mcp.Server, svc *api.Service) {
	type args struct {
		appRefArgs
		api.DomainChange
	}
	schema, err := jsonschema.For[args](nil)
	if err != nil {
		panic(err)
	}
	srv.AddTool(&mcp.Tool{
		Name: toolSetDomain, InputSchema: schema,
		Description: "Set one existing domain setting to a boolean value: host_tls (ALL apps on this host), exposed (keeps paths), redirect_to_primary (whole host even if not exposed), or primary (true only; retargets redirects). Requires write and expected_revision from krill_domain_settings. Never auto-refresh on conflict. A repeat with the current revision reconciles labels without rewriting the setting. Check label_sync; saved does not prove live routing.",
	}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return runAgentTool(ctx, req, toolSetDomain, true, func(ctx context.Context, id api.Identity) (api.DomainSettingsResult, error) {
			var app string
			in, err := api.DecodeDomainChange(req.Params.Arguments, &app)
			if err != nil {
				return api.DomainSettingsResult{}, err
			}
			return svc.SetDomain(ctx, id, app, in)
		}), nil
	})
}
