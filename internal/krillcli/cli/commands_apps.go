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
