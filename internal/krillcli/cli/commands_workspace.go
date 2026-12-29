package cli

import "github.com/spf13/cobra"

func addWorkspaceCommands(root *cobra.Command) {
	root.AddCommand(
		newLoginCmd(),
		newContextCmd(),
		newAppsCmd(),
		newWhoamiCmd(),
	)
}

func addVersionCommands(root *cobra.Command) {
	root.AddCommand(newVersionCmd())
}
