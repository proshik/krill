package cli

import (
	"errors"

	"github.com/spf13/cobra"
)

func newMonitoringCmd() *cobra.Command {
	var ranges []string
	cmd := &cobra.Command{
		Use:   "monitoring",
		Short: "Print cluster-wide CPU and memory by node and service group as JSON (operator)",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			var window *string
			if len(ranges) > 1 {
				return usageErr(errors.New("--range must not be repeated"))
			}
			if len(ranges) == 1 {
				window = &ranges[0]
			}
			s, err := connect(false)
			if err != nil {
				return err
			}
			out, err := s.api.Monitoring(cmd.Context(), window)
			if err != nil {
				return err
			}
			return printJSON(out)
		},
	}
	cmd.Flags().StringArrayVar(&ranges, "range", nil, "include history for 1h, 6h or 24h (default: summary only)")
	return cmd
}
