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

func stateBackupTools(svc *api.StateBackups) []toolRegistration {
	if svc == nil {
		svc = &api.StateBackups{}
	}
	const operator = " Requires an operator token with live organization and instance admin rights."
	return []toolRegistration{
		stateBackupTool(toolStateBackupOverview, "Read readiness, schedule and recent history for instance state backups."+operator, false,
			func(ctx context.Context, id api.Identity, _ emptyArgs) (api.StateBackupOverview, error) {
				return svc.Overview(ctx, id)
			}),
		stateBackupTool(toolStateBackupStatus, "Read one instance state backup result by ID: running, stored, failed, or unknown. Stored confirms upload, not restore."+operator, false, svc.Status),
		stateBackupTool(toolStateBackupRun, "Run an instance state backup with its saved settings. Supply a fresh UUID for a new run or reuse the same UUID after a lost response; a repeat never starts a second snapshot. This applies the configured retention."+operator, true,
			func(ctx context.Context, id api.Identity, in api.StateBackupInput) (api.StateBackupResult, error) {
				out, _, err := svc.Start(ctx, id, in)
				return out, err
			}),
		stateBackupSettingsTool(svc, "krill_state_backup_set_settings", "Save a non-secret policy or preview a proposed target. Applying a target requires protected operator input outside MCP."+operator, api.DecodeStateBackupSettings,
			func(writes api.StateBackupWrites, ctx context.Context, id api.Identity, in api.StateBackupSettingsInput) (api.StateBackupSettingsResult, error) {
				return writes.Settings(ctx, id, in, false)
			}),
		stateBackupSettingsTool(svc, "krill_state_backup_set_enabled", "Set the desired enabled state at the supplied revision. Pausing skips the pre-update snapshot; manual UUID runs remain available."+operator,
			api.DecodeStateBackupEnabled, api.StateBackupWrites.Enabled),
	}
}

func stateBackupSettingsTool[In any](svc *api.StateBackups, name, description string, decode func([]byte) (In, error),
	call func(api.StateBackupWrites, context.Context, api.Identity, In) (api.StateBackupSettingsResult, error)) toolRegistration {
	return toolRegistration{name, func(srv *mcp.Server, stock *api.Service) {
		schema, err := jsonschema.For[In](nil)
		if err != nil {
			panic(err)
		}
		srv.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: schema},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return runAgentTool(ctx, req, name, true, func(ctx context.Context, id api.Identity) (api.StateBackupSettingsResult, error) {
					if err := svc.AuthorizeSettings(id); err != nil {
						return api.StateBackupSettingsResult{}, err
					}
					in, err := decode(req.Params.Arguments)
					if err != nil {
						return api.StateBackupSettingsResult{}, err
					}
					return call(svc.Writes(stock), ctx, id, in)
				}), nil
			})
	}}
}

func stateBackupTool[In, Out any](name, description string, mutates bool, call func(context.Context, api.Identity, In) (Out, error)) toolRegistration {
	return toolRegistration{name, func(srv *mcp.Server, _ *api.Service) {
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
	}}
}
