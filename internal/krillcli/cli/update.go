package cli

import (
	"errors"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/spf13/cobra"
)

func newUpdateCmd() *cobra.Command {
	root := &cobra.Command{Use: "update", Short: "Manage the Krill instance, not this CLI (operator; JSON output)"}
	for verb, short := range map[string]string{
		"status": "Show versions, phase and blockers",
		"check":  "Refresh the release check (once a minute)",
	} {
		root.AddCommand(&cobra.Command{Use: verb, Short: short, Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, args []string) error {
			s, err := connect(false)
			if err != nil {
				return err
			}
			out, err := s.api.UpdateStatus(cmd.Context(), verb == "check")
			if err != nil {
				return err
			}
			return printJSON(out)
		}})
	}
	for _, verb := range []string{"operation", "install", "rollback"} {
		use, short, n := verb+" EXPECTED_TAG UUID", "Restart into the exact release; keep this UUID for retries and check the operation after reconnecting", 2
		if verb == "operation" {
			use, short, n = "operation UUID", "Read one restart result; only confirmed proves startup", 1
		}
		root.AddCommand(&cobra.Command{Use: use, Short: short, Args: usageArgs(cobra.ExactArgs(n)), RunE: func(cmd *cobra.Command, args []string) error {
			s, err := connect(false)
			if err != nil {
				return err
			}
			id, tag := args[0], ""
			if len(args) == 2 {
				tag, id = args[0], args[1]
			}
			out, err := s.api.UpdateOperation(cmd.Context(), verb, id, tag)
			if err != nil {
				var ae *client.APIError
				if errors.As(err, &ae) && (ae.IsUnauthorized() || ae.IsForbidden() || ae.IsConflict() || ae.HTTPStatus == 400 || ae.HTTPStatus == 423) {
					return err
				}
				return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: errors.New("outcome unconfirmed; reconnect to a supported server and check operation with the same UUID")}
			}
			if err := printJSON(out); err != nil {
				return err
			}
			switch out.Status {
			case "unknown":
				return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: errors.New("update outcome unknown; do not submit a new UUID")}
			case "failed", "interrupted", "reverted":
				return &deployflow.Failure{Code: deployflow.ExitFailed, Err: errors.New("instance update did not complete")}
			}
			return nil
		}})
	}
	return root
}
