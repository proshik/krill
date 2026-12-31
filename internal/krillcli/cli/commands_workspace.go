package cli

import "github.com/spf13/cobra"

func addWorkspaceCommands(root *cobra.Command) {
	addMembersCommands(root)
	root.AddCommand(
		newLoginCmd(),
		newContextCmd(),
		newAppsCmd(),
		newWhoamiCmd(),
		workspaceReadCommand(false),
		workspaceReadCommand(true),
		workspaceWriteCommand("create-project NAME", "Create a project in the token's organization", "project"),
		workspaceWriteCommand("create-environment PROJECT_ID NAME", "Create an empty environment", "environment"),
		workspaceWriteCommand("rename-project PROJECT_ID NAME", "Rename a project without changing its slug", "rename"),
	)
	addSystemsCommands(root)
}

func addVersionCommands(root *cobra.Command) {
	root.AddCommand(newVersionCmd())
}
