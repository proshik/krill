package mcpsrv

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

type systemsEnvArgs struct {
	EnvironmentID int64 `json:"environment_id"`
}
type topologyArgs struct {
	ProjectID *int64 `json:"project_id,omitempty"`
}
type systemRevisionArgs struct {
	systemsEnvArgs
	ExpectedRevision string `json:"expected_revision"`
}
type systemCreateArgs struct {
	systemRevisionArgs
	Name string `json:"name"`
}
type systemTargetArgs struct {
	systemRevisionArgs
	SystemID int64 `json:"system_id"`
}
type systemRenameArgs struct {
	systemTargetArgs
	Name string `json:"name"`
}
type systemDeleteArgs struct {
	systemTargetArgs
	Confirm bool `json:"confirm"`
}
type systemAppArgs struct {
	systemTargetArgs
	ApplicationID int64 `json:"application_id"`
}
type systemMoveArgs struct {
	systemAppArgs
	SourceSystemID int64 `json:"source_system_id"`
}

func systemsTool[In any](name, description, action string, write bool) toolRegistration {
	return toolRegistration{name, func(srv *mcp.Server, svc *api.Service) {
		schema, err := jsonschema.For[In](nil)
		if err != nil {
			panic(err)
		}
		srv.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: schema}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return runAgentTool(ctx, req, name, write, func(ctx context.Context, id api.Identity) (any, error) {
				if err := api.CheckSystemsAccess(id, action); err != nil {
					return nil, err
				}
				raw := req.Params.Arguments
				if write {
					return svc.ChangeSystems(ctx, id, action, raw)
				}
				if action == "topology" && len(raw) == 0 {
					raw = []byte(`{}`)
				}
				selector, err := api.DecodeSystemsSelector(raw, action == "topology")
				if err != nil {
					return nil, err
				}
				switch action {
				case "schema":
					return svc.EnvironmentGraph(ctx, id, selector)
				case "systems":
					return svc.ReadSystems(ctx, id, selector)
				default:
					return svc.OrganizationTopology(ctx, id, selector)
				}
			}), nil
		})
	}}
}

func systemTools() []toolRegistration {
	return []toolRegistration{
		systemsTool[systemsEnvArgs]("krill_environment_schema", "Read an environment's resources, systems, placement and dependency graph without credentials.", "schema", false),
		systemsTool[systemsEnvArgs]("krill_list_systems", "Read system membership (including empty groups) and the current grouping revision.", "systems", false),
		systemsTool[topologyArgs]("krill_topology", "Read a sanitized organization topology, optionally for one project. Requires a live organization admin or owner.", "topology", false),
		systemsTool[systemCreateArgs]("krill_create_system", "Create an empty group at the expected revision. Requires a live operator.", "create", true),
		systemsTool[systemRenameArgs]("krill_rename_system", "Rename a group at the expected revision. Requires a live operator.", "rename", true),
		systemsTool[systemAppArgs]("krill_add_system_app", "Add an ungrouped app at the expected revision, without deploying it. Requires a live operator.", "add", true),
		systemsTool[systemAppArgs]("krill_remove_system_app", "Remove an app's membership at the expected revision. Requires a live operator.", "remove", true),
		systemsTool[systemMoveArgs]("krill_move_system_app", "Move an app between explicit source and destination groups at the expected revision. Requires a live operator.", "move", true),
		systemsTool[systemDeleteArgs]("krill_delete_system", "Delete only grouping, with explicit confirmation and expected revision. Requires a live operator.", "delete", true),
	}
}
