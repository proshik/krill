package cli

import "github.com/spf13/cobra"

func addConfigCommands(root *cobra.Command) {
	root.AddCommand(newConfigCmd())
}

func addEnvCommands(root *cobra.Command) {
	root.AddCommand(newEnvCmd())
}
