package cli

import "github.com/spf13/cobra"

func addLinkCommands(root *cobra.Command) {
	root.AddCommand(newLinkCmd())
}
