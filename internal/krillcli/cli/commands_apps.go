package cli

import "github.com/spf13/cobra"

func addDeployCommands(root *cobra.Command) {
	root.AddCommand(
		newDeployCmd(),
		newRemoteDeployCmd(),
	)
}

func addRuntimeCommands(root *cobra.Command) {
	root.AddCommand(
		newRuntimeCmd("set-volume", "volumes", "Add, set owner or detach a named volume (operator)"),
		newRuntimeCmd("set-port", "ports", "Add or remove a published port (operator)"),
		newRuntimeCmd("set-healthcheck", "healthcheck", "Patch the container healthcheck (operator)"),
		newResourcesCmd(),
		newAutoDeployCmd(false),
		newAutoDeployCmd(true),
		newAutoDeployCredentialCmd(),
		newSourceCmd("source", "APP", "Read saved source and revision (JSON, stock only)"),
		newSourceCmd("set-source", "APP", "Save a confirmed source draft without deploying (operator, JSON stdin)"),
		newSourceCmd("create-git-app", "ENV_ID", "Create a confirmed internal Git app without deploying (operator, JSON stdin)"),
		newPlacementCmd(false),
		newPlacementCmd(true),
	)
}

func addLifecycleCommands(root *cobra.Command) {
	root.AddCommand(
		newStopCmd(),
		newReloadCmd(),
		newRebuildCmd(),
		newApplySettingsCmd(),
		newRollbackCmd(),
	)
}
