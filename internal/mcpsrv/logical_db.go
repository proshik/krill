package mcpsrv

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

const toolUnlinkDatabase = "krill_unlink_database"

type databaseEnvArgs struct {
	Environment string `json:"environment"`
}
type databaseArgs struct {
	databaseEnvArgs
	DatabaseID int64 `json:"database_id"`
}
type unlinkArgs struct {
	appRefArgs
	api.UnlinkInput
}

func databaseTool[T any](name, description string, call func(context.Context, *api.Service, api.Identity, []byte) (any, error)) toolRegistration {
	return toolRegistration{name, func(srv *mcp.Server, svc *api.Service) {
		schema, err := jsonschema.For[T](nil)
		if err != nil {
			panic(err)
		}
		srv.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: schema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return runAgentTool(ctx, req, name, name == toolUnlinkDatabase, func(ctx context.Context, id api.Identity) (any, error) {
				return call(ctx, svc, id, req.Params.Arguments)
			}), nil
		})
	}}
}

func listDatabases(ctx context.Context, svc *api.Service, id api.Identity, raw []byte) (any, error) {
	env, _, err := api.DecodeDatabaseSelector(raw, "environment", false)
	if err != nil {
		return nil, err
	}
	return svc.ListDatabases(ctx, id, env)
}

func getDatabase(ctx context.Context, svc *api.Service, id api.Identity, raw []byte) (any, error) {
	env, n, err := api.DecodeDatabaseSelector(raw, "environment", true)
	if err != nil {
		return nil, err
	}
	return svc.GetDatabase(ctx, id, env, n)
}

func databaseStats(ctx context.Context, svc *api.Service, id api.Identity, raw []byte) (any, error) {
	if err := api.CheckDatabaseOperator(id); err != nil {
		return nil, err
	}
	env, n, err := api.DecodeDatabaseSelector(raw, "environment", true)
	if err != nil {
		return nil, err
	}
	return svc.DatabaseStats(ctx, id, env, n)
}

func listDBLinks(ctx context.Context, svc *api.Service, id api.Identity, raw []byte) (any, error) {
	app, _, err := api.DecodeDatabaseSelector(raw, "app", false)
	if err != nil {
		return nil, err
	}
	return svc.ListDBLinks(ctx, id, app)
}

func unlinkDatabase(ctx context.Context, svc *api.Service, id api.Identity, raw []byte) (any, error) {
	return svc.UnlinkDatabase(ctx, id, "", raw)
}
