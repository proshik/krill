package cli

import "github.com/spf13/cobra"

func addBackupCommands(root *cobra.Command) {
	root.AddCommand(
		newBackupsCmd(),
		newStateBackupCmd(),
	)
}
