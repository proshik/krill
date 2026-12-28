package cli

import "github.com/spf13/cobra"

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
		RunE: draftCommand("resources"),
	}
}
