package cli

import "github.com/spf13/cobra"

func addStatusCommands(root *cobra.Command) {
	root.AddCommand(newStatusCmd(), newMonitoringCmd())
}

func addHistoryCommands(root *cobra.Command) {
	root.AddCommand(
		newLogsCmd(),
		newDeploymentsCmd(),
		newDeploymentCmd(),
	)
}
