package mcpsrv

import "github.com/proshik/krill/internal/api"

func workspaceTools() []toolRegistration {
	return append([]toolRegistration{
		{toolWhoami, registerWhoami},
		{toolListApps, registerListApps},
		memberTool[memberListArgs]("krill_list_members", "List minimal organization memberships with an explicit membership grant.", ""),
		memberTool[memberAddArgs]("krill_add_member", "Accept a confirmed join request in this organization. Requires a membership management grant and a live owner.", api.MemberAdd),
		memberTool[memberRoleArgs]("krill_set_member_role", "Change a member or admin at the expected revision. Revokes elevated tokens for this membership.", api.MemberRole),
		memberTool[memberTargetArgs]("krill_remove_member", "Remove a member or admin at the expected revision. Revokes their organization tokens.", api.MemberRemove),
		workspaceTool[workspaceReadArgs]("krill_workspace", "Read the organization catalog, including empty projects and environments and stored counts and statuses.", "", false),
		workspaceTool[workspaceSearchArgs]("krill_workspace_search", "Search visible workspace resource names in the token's organization.", "", true),
		workspaceTool[workspaceProjectArgs]("krill_create_project", "Create or retrieve an identical project. Requires a live operator.", api.WorkspaceCreateProject, false),
		workspaceTool[workspaceChangeArgs]("krill_create_environment", "Create or retrieve an identical environment in a project at its expected revision. Requires a live operator.", api.WorkspaceCreateEnvironment, false),
		workspaceTool[workspaceChangeArgs]("krill_rename_project", "Change only a project's display name at its expected revision. Requires a live operator.", api.WorkspaceRenameProject, false),
	}, systemTools()...)
}
