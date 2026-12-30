package mcpsrv

import (
	"context"

	"github.com/proshik/krill/internal/api"
)

type dbInstancesListArgs struct {
	After int64 `json:"after_id,omitempty"`
}
type dbInstanceArgs struct {
	ID int64 `json:"id"`
}
type dbInstanceActionArgs struct {
	dbInstanceArgs
	api.DBInstanceActionInput
}
type dbInstanceOperationArgs struct {
	dbInstanceArgs
	RequestID string `json:"request_id"`
}

func dbInstanceTools() []toolRegistration {
	out := []toolRegistration{
		databaseTool[dbInstancesListArgs]("krill_list_db_instances", "List up to 100 organization database instances, without credentials or node identities. Continue with after_id.", dbInstanceCall("list")),
		databaseTool[dbInstanceArgs]("krill_get_db_instance", "Read one organization database instance and known consumers without credentials or node identities.", dbInstanceCall("get")),
		databaseTool[dbInstanceArgs]("krill_db_instance_placement", "Read exact placement of an organization database instance. Operator only.", dbInstanceCall("placement")),
		databaseTool[dbInstanceArgs]("krill_db_instance_diagnostics", "Read bounded Swarm diagnostics and current revision, without database output. Operator only.", dbInstanceCall("diagnostics")),
		databaseTool[dbInstanceOperationArgs]("krill_db_instance_operation", "Read a saved operation receipt by request ID. An unknown result is not safe to retry automatically. Operator only.", dbInstanceCall("operation")),
		databaseTool[api.DBInstanceCreateInput]("krill_create_db_instance", "Create an internal database instance record only. Operator only. After explicit user confirmation, set confirm:true. Does not deploy.", func(ctx context.Context, svc *api.Service, id api.Identity, raw []byte) (any, error) {
			out, _, err := svc.CreateDBInstance(ctx, id, raw)
			return out, err
		}),
	}
	for _, action := range []string{"deploy", "start", "stop"} {
		out = append(out, databaseTool[dbInstanceActionArgs]("krill_"+action+"_db_instance", "Database instance "+action+". Operator only. Use the current diagnostic revision and a new request UUID after explicit user confirmation. Never retry automatically; check the receipt by request ID.", dbInstanceCall(action)))
	}
	return out
}

func dbInstanceCall(action string) func(context.Context, *api.Service, api.Identity, []byte) (any, error) {
	return func(ctx context.Context, svc *api.Service, id api.Identity, raw []byte) (any, error) {
		if err := api.CheckDBInstanceAccess(id, action != "get" && action != "list"); err != nil {
			return nil, err
		}
		n, after, key, body, err := api.DecodeDBInstanceToolArgs(raw, action)
		if err != nil {
			return nil, err
		}
		switch action {
		case "list":
			return svc.ListDBInstances(ctx, id, after)
		case "get":
			return svc.GetDBInstance(ctx, id, n)
		case "placement":
			return svc.DBInstancePlacement(ctx, id, n)
		case "diagnostics":
			return svc.DBInstanceDiagnostics(ctx, id, n)
		case "operation":
			return svc.GetDBInstanceOperation(ctx, id, n, key)
		default:
			return svc.RunDBInstanceOperation(ctx, id, n, action, body)
		}
	}
}
