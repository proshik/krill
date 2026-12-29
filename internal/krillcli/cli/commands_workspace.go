package cli

import "github.com/spf13/cobra"

func addWorkspaceCommands(root *cobra.Command) {
	root.AddCommand(
		newLoginCmd(),
		newContextCmd(),
		newAppsCmd(),
		newWhoamiCmd(),
	)
	addSystemsCommands(root)
}

func addVersionCommands(root *cobra.Command) {
	root.AddCommand(newVersionCmd())
}
