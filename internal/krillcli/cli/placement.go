package cli

import (
	"errors"
	"io"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/spf13/cobra"
)

func newPlacementCmd(write bool) *cobra.Command {
	cmd := &cobra.Command{Use: "placement APP", Short: "Read saved placement, eligible Swarm IDs and revision (operator)", Args: usageArgs(cobra.ExactArgs(1))}
	if write {
		cmd.Use = "set-placement APP"
		cmd.Short = "Save placement and reconcile node labels (operator, JSON from stdin)"
		cmd.Long = `Send expected_revision from placement, mode and node_ids ([] for any,
non-empty eligible IDs for pin or global). Global runs one task per selected node.
No deploy, but labels can move or stop tasks immediately. Check label_sync even
on exit 0. Re-read before retrying; never auto-refresh the revision.`
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		s, err := connect(false)
		if err != nil {
			return err
		}
		if !client.WellFormedRef(args[0]) {
			return usageErr(errors.New("APP must be an ID or project/environment/app"))
		}
		var out client.Placement
		if write {
			// A pipe may still be open when the CLI receives an interrupt.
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
				out, err = s.api.SavePlacement(cmd.Context(), args[0], raw)
			}
		} else {
			out, err = s.api.AppPlacement(cmd.Context(), args[0])
		}
		if err != nil {
			return err
		}
		return printJSON(out)
	}
	return cmd
}
