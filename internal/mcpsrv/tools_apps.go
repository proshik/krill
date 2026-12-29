package mcpsrv

import (
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/proshik/krill/internal/api"
)

func lifecycleTools() []toolRegistration {
	return []toolRegistration{
		{toolDeploy, registerDeploy},
		{toolApplySettings, registerApplySettings},
		{toolRollback, registerRollback},
		{toolRebuild, registerRebuild},
		{toolReload, registerReload},
		{toolStop, registerStop},
		{toolSetEnv, func(srv *mcp.Server, svc *api.Service) {
			registerSetEnv(srv, svc, "The change is saved but NOT applied to the running container: call krill_deploy afterwards for it to take effect.")
		}},
	}
}

func runtimeTools() []toolRegistration {
	return []toolRegistration{
		{toolAppConfig, registerAppConfig},
		runtimeTool[volumeArgs]("krill_set_volume", "volumes", "Operator: add a named volume (mount_path, optional owner), set action owner (empty clears), or detach by name without destroying data. Backup schedules block detach."),
		runtimeTool[portArgs]("krill_set_port", "ports", "Operator: add or remove a raw published host_port and protocol (tcp/udp). Include container_port only for add. Bypasses Traefik."),
		runtimeTool[healthArgs]("krill_set_healthcheck", "healthcheck", "Operator: patch the container healthcheck. Omit command to preserve it, or send only an empty command to remove the override. Never put secrets in tool arguments."),
		{toolSetResources, registerSetResources},
		placementTool[appRefArgs]("krill_app_placement", "Operator in this organization: read saved placement, eligible Swarm IDs and the revision for krill_set_placement. Not live tasks or label verification.", false),
		placementTool[placementArgs]("krill_set_placement", "Operator in this organization: send expected_revision from krill_app_placement, mode and complete node_ids (any: [], pin/global: eligible IDs; global runs once per eligible selected node). No deploy, but labels can immediately move or stop tasks. Inspect label_sync and re-read before retrying.", true),
		runtimeTool[batchArgs]("krill_batch_env", "env-batch", "Write: atomically edit 1-128 distinct literal keys with value or remove:true. Use protected REST or CLI stdin for sensitive input, not a model transcript."),
	}
}
