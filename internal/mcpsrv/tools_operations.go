package mcpsrv

import "github.com/proshik/krill/internal/api"

func operationTools(svc *api.Updates) []toolRegistration {
	return append([]toolRegistration{
		updateTool(svc, "status", "Show Krill instance versions, updater phase and install/rollback blockers. Latest is cached."),
		updateTool(svc, "check", "Refresh the instance release check (once per minute). installer_required blocks a binary-only install."),
		updateTool(svc, "install", "Install exactly expected_tag, the checked latest release, and restart Krill. Use a fresh UUID id; retry only with the same id and tag. Admission is not success: reconnect and read krill_update_operation."),
		updateTool(svc, "rollback", "Roll back the Krill instance to exactly expected_tag, the previous release, and restart. Use a fresh UUID id; retry only with the same id and tag. Reconnect and read krill_update_operation."),
		updateTool(svc, "operation", "Read an instance update or rollback by UUID id. Only confirmed proves startup for that operation. Unknown or an older server without this tool is inconclusive."),
	}, notificationTools()...)
}
