package cli

import "github.com/spf13/cobra"

func newPlacementCmd(write bool) *cobra.Command {
	cmd := &cobra.Command{Use: "placement APP", Short: "Read saved placement, eligible Swarm IDs and revision (operator)", Args: usageArgs(cobra.ExactArgs(1))}
	if write {
		cmd.Use = "set-placement APP"
		cmd.Short = "Save placement and reconcile node labels (operator, JSON from stdin)"
		cmd.Long = `Send expected_revision from placement, mode and node_ids ([] for any,
non-empty eligible IDs for pin or global). Global runs one task per selected node.
No deploy, but labels can move or stop tasks immediately. Check label_sync even
on exit 0. Re-read before retrying; never auto-refresh the revision.`
		cmd.RunE = draftCommand("placement")
		return cmd
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		s, err := connect(false)
		if err != nil {
			return err
		}
		out, err := s.api.AppPlacement(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	return cmd
}
