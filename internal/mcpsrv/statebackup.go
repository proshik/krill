package mcpsrv

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

const (
	toolStateBackupOverview = "krill_state_backup_overview"
	toolStateBackupStatus   = "krill_state_backup_status"
	toolStateBackupRun      = "krill_state_backup_run"
)

func registerStateBackupTools(srv *mcp.Server, svc *api.StateBackups) {
	if svc == nil {
		svc = &api.StateBackups{}
	}
	const operator = " Requires an operator token with live organization and instance admin rights."
	addStateBackupTool(srv, toolStateBackupOverview, "Read readiness and whether the instance state backup slot is busy."+operator, false,
		func(ctx context.Context, id api.Identity, _ emptyArgs) (api.StateBackupOverview, error) {
			return svc.Overview(ctx, id)
		})
	addStateBackupTool(srv, toolStateBackupStatus, "Read one instance state backup result by ID: running, stored, failed, or unknown. Stored confirms upload, not restore."+operator, false, svc.Status)
	addStateBackupTool(srv, toolStateBackupRun, "Run an instance state backup with its saved settings. Supply a fresh UUID for a new run or reuse the same UUID after a lost response; a repeat never starts a second snapshot. This applies the configured retention."+operator, true,
		func(ctx context.Context, id api.Identity, in api.StateBackupInput) (api.StateBackupResult, error) {
			out, _, err := svc.Start(ctx, id, in)
			return out, err
		})
}

func addStateBackupTool[In, Out any](srv *mcp.Server, name, description string, mutates bool, call func(context.Context, api.Identity, In) (Out, error)) {
	schema, err := jsonschema.For[In](nil)
	if err != nil {
		panic(err)
	}
	srv.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: schema},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return runAgentTool(ctx, req, name, mutates, func(ctx context.Context, id api.Identity) (Out, error) {
				var in In
				if args := req.Params.Arguments; len(args) != 0 {
					d := json.NewDecoder(bytes.NewReader(args))
					d.DisallowUnknownFields()
					if err := d.Decode(&in); err != nil {
						var zero Out
						return zero, api.Invalid("expected valid state backup arguments")
					}
				}
				return call(ctx, id, in)
			}), nil
		})
}
