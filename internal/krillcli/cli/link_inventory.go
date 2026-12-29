package cli

import "github.com/spf13/cobra"

func linkInventoryCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "inventory",
		Short: "Print Link sessions, requirements and egress policy as JSON (not proof of delivery)",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := connect(false)
			if err != nil {
				return err
			}
			out, err := s.api.LinkInventory(cmd.Context())
			if err != nil {
				return err
			}
			return printJSON(out)
		},
	}
}
