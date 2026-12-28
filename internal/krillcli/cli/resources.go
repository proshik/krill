package cli

import (
	"errors"
	"io"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/spf13/cobra"
)

func newResourcesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set-resources APP",
		Short: "Save resource settings (operator, JSON from stdin; no deploy)",
		Long: `Pass expected_revision from config and the fields to change on stdin:
memory_limit (min 6m) and cpu_limit (min 0.01) are strings; empty restores inheritance.
Other fields: replicas (1-20), restart_condition (any/on-failure/none),
restart_max_attempts (0-2147483647).
Prints the saved revision as JSON. Does not deploy. Never auto-retry a conflict.`,
		Args: usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := connect(false)
			if err != nil {
				return err
			}
			if !client.WellFormedRef(args[0]) {
				return usageErr(errors.New("APP must be an ID or project/environment/app"))
			}
			// A pipe can stay open even after the CLI receives an interrupt.
			input := make(chan []byte, 1)
			in := cmd.InOrStdin()
			go func() {
				raw, err := io.ReadAll(io.LimitReader(in, client.RuntimeBodyLimit+1))
				if err != nil {
					raw = nil
				}
				input <- raw
			}()
			select {
			case <-cmd.Context().Done():
				return cmd.Context().Err()
			case raw := <-input:
				out, err := s.api.SaveResources(cmd.Context(), args[0], raw)
				if err != nil {
					return err
				}
				return printJSON(out)
			}
		},
	}
}
