package cli

import "github.com/spf13/cobra"

func addOperatorCommands(root *cobra.Command) {
	root.AddCommand(newUpdateCmd(), newNotificationsCmd())
}
