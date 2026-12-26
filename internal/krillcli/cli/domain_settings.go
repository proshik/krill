package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/proshik/krill/internal/krillcli/client"
)

func newDomainSettingsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "domain-settings APP HOST",
		Short: "Read saved settings and revision for an existing host (JSON, not a live route check)",
		Args:  usageArgs(cobra.ExactArgs(2)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !client.WellFormedRef(args[0]) {
				return usageErr(fmt.Errorf("APP must be an ID or project/environment/app"))
			}
			s, err := connect(false)
			if err != nil {
				return err
			}
			out, err := s.api.DomainSettings(cmd.Context(), args[0], args[1])
			if err != nil {
				return err
			}
			return printJSON(out)
		},
	}
}

func newSetDomainCmd() *cobra.Command {
	var revision string
	cmd := &cobra.Command{
		Use:   "set-domain APP HOST SETTING true|false --expected-revision REV",
		Short: "Save one domain setting (JSON, not a live route check)",
		Long: `Set host_tls (all apps sharing this host), exposed (preserves paths),
redirect_to_primary (the whole host even when not exposed), or primary (true
only; moves all redirects). Inspect label_sync and verify traffic separately.`,
		Args: usageArgs(cobra.ExactArgs(4)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !client.WellFormedRef(args[0]) || revision == "" || args[3] != "true" && args[3] != "false" {
				return usageErr(fmt.Errorf("pass an app ID or project/environment/app, an explicit true or false, and --expected-revision"))
			}
			s, err := connect(false)
			if err != nil {
				return err
			}
			out, err := s.api.SetDomain(cmd.Context(), args[0], client.DomainChange{Host: args[1], Setting: args[2], Value: args[3] == "true", ExpectedRevision: revision})
			if err != nil {
				return err
			}
			return printJSON(out)
		},
	}
	cmd.Flags().StringVar(&revision, "expected-revision", "", "revision from domain-settings; do not refresh automatically")
	return cmd
}
