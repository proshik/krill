package cli

import "github.com/spf13/cobra"

func addDomainCommands(root *cobra.Command) {
	root.AddCommand(
		newDomainsCmd(),
		newDomainSettingsCmd(),
		newSetDomainCmd(),
		newDomainPathsCmd(),
		newSetDomainPathsCmd(),
		newDetachDomainCmd(),
	)
}
