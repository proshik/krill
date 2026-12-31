package mcpsrv

import (
	"context"
	"log/slog"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

func scheduleTool(name, action, description string, fields map[string]string, required ...string) toolRegistration {
	return toolRegistration{name, func(srv *mcp.Server, service *api.Service) {
		properties := make(map[string]*jsonschema.Schema, len(fields))
		for key, kind := range fields {
			properties[key] = &jsonschema.Schema{Type: kind}
		}
		schema := &jsonschema.Schema{Type: "object", Properties: properties, Required: required}
		srv.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: schema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			ctx, id, denied := callerIdentity(ctx, req)
			if denied != nil {
				return denied, nil
			}
			ctx, cancel := requestScoped(ctx, req)
			defer cancel()
			svc, actor, err := service.BearerBackupSchedules(id)
			if err != nil {
				return toolError(ctx, err), nil
			}
			if err := svc.Authorize(ctx, actor); err != nil {
				return toolError(ctx, err), nil
			}
			out, err := runScheduleTool(ctx, action, svc, actor, req.Params.Arguments)
			if err != nil {
				return toolError(ctx, err), nil
			}
			if receipt, ok := out.(api.BackupScheduleReceipt); ok && action != "receipt" {
				slog.Info("backup schedule policy accepted", "token_id", id.TokenID, "org_id", id.OrgID, "kind", receipt.Policy.Kind, "backup_id", receipt.Policy.ID, "action", action, "changed", receipt.Changed, "scheduler", receipt.Scheduler)
			}
			return jsonResult(ctx, out), nil
		})
	}}
}

func runScheduleTool(ctx context.Context, action string, svc *api.BackupScheduleService, actor api.ScheduleActor, raw []byte) (any, error) {
	var ref api.BackupScheduleRef
	switch action {
	case "preview":
		in, err := api.DecodeBackupScheduleInput(raw)
		if err != nil {
			return nil, err
		}
		return svc.Preview(ctx, actor, in, api.ScheduleParent{})
	case "inspect":
		ref, err := api.DecodeBackupScheduleRef(raw)
		if err != nil {
			return nil, err
		}
		return svc.Inspect(ctx, actor, ref, api.ScheduleParent{})
	case "receipt":
		id, err := api.DecodeBackupScheduleOperation(raw)
		if err != nil {
			return nil, err
		}
		return svc.ReadReceipt(ctx, actor, id)
	}
	var target *api.BackupScheduleRef
	if action != "create" {
		target = &ref
	}
	in, err := api.DecodeBackupScheduleApply(raw, action == "delete", target)
	if err != nil {
		return nil, err
	}
	return svc.Apply(ctx, actor, action, ref, in, api.ScheduleParent{})
}

func backupScheduleTools() []toolRegistration {
	return []toolRegistration{
		scheduleTool("krill_get_backup_schedule", "inspect", "Inspect a configured tenant backup schedule by its exact kind and schedule ID (operator).", map[string]string{"kind": "string", "id": "integer"}, "kind", "id"),
		scheduleTool("krill_preview_backup_schedule", "preview", "Preview create, enabled or delete by exact ID. Review the effective storage area and retention, including manual runs. No S3 access (operator).", map[string]string{"action": "string", "kind": "string", "id": "integer", "source_id": "integer", "destination_id": "integer", "prefix": "string", "retention": "integer", "preset": "string", "cron": "string", "enabled": "boolean", "expected_revision": "string"}, "action", "kind"),
		scheduleTool("krill_create_backup_schedule", "create", "Confirm a preview to save one schedule. Does not start a backup (operator).", map[string]string{"operation_id": "string", "confirmation": "string", "policy_hash": "string"}, "operation_id", "confirmation", "policy_hash"),
		scheduleTool("krill_set_backup_schedule_enabled", "enabled", "Confirm the previewed desired enabled state of the exact configuration (operator).", map[string]string{"kind": "string", "id": "integer", "operation_id": "string", "confirmation": "string", "policy_hash": "string"}, "kind", "id", "operation_id", "confirmation", "policy_hash"),
		scheduleTool("krill_delete_backup_schedule", "delete", "Confirm removal of the exact configuration, not any stored copies (operator).", map[string]string{"kind": "string", "id": "integer", "confirm_id": "integer", "operation_id": "string", "confirmation": "string", "policy_hash": "string"}, "kind", "id", "confirm_id", "operation_id", "confirmation", "policy_hash"),
		scheduleTool("krill_backup_schedule_operation", "receipt", "Read an accepted operation receipt for the current actor; never repeats a write (operator).", map[string]string{"operation_id": "string"}, "operation_id"),
	}
}
