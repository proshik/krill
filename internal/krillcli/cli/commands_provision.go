package cli

import "github.com/spf13/cobra"

func addProvisionCommands(root *cobra.Command) {
	root.AddCommand(newInitCmd(), newCreateDatabaseCmd(), newCreateAppCmd(), newAddDomainCmd(), newLinkDatabaseCmd())
}

const (
	provisionHelp = `On stock Krill, use create-database, create-app, add-domain and link-database
with provision access in an existing project/environment. Use workspace to find
IDs; create-project and create-environment require a live operator instead.
No local project or deploy is involved. Confirm public access and HTTPS first.`
	noAppsHint   = "No applications. Use krill-cli create-app with provision access or the Krill web UI."
	initNeedsApp = "this organization has no applications yet — use krill-cli create-app with provision access or the Krill web UI first"
)
