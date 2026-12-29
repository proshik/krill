package cli

import "github.com/spf13/cobra"

func addProvisionCommands(root *cobra.Command) {
	root.AddCommand(newInitCmd())
}

const (
	provisionHelp = `Applications, projects and environments are created in the Krill web UI;
this tool only deploys ones that already exist.`
	noAppsHint   = "No applications. Create one in the Krill web UI."
	initNeedsApp = "this organization has no applications yet — create one in the Krill web UI first"
)
