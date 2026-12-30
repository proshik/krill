package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/spf13/cobra"
)

func newStateBackupCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "state-backup", Short: "Run or check a backup of the Krill instance (operator)"}
	cmd.AddCommand(&cobra.Command{
		Use:   "status [UUID]",
		Short: "Show readiness, or the exact result of one backup",
		Args:  usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := connect(false)
			if err != nil {
				return err
			}
			if len(args) == 1 {
				out, err := s.api.StateBackupStatus(cmd.Context(), args[0])
				if err != nil {
					if stateBackupRefused(err) {
						return err
					}
					return stateBackupUnconfirmed("result could not be confirmed; check status with the same UUID")
				}
				return printStateBackupResult(out)
			}
			out, err := s.api.StateBackupOverview(cmd.Context())
			if err != nil {
				return err
			}
			if g.asJSON {
				return printJSON(out)
			}
			fmt.Printf("ready: %s · enabled: %s · busy: %s\n", yesNo(out.Ready), yesNo(out.Enabled), yesNo(out.Busy))
			if out.Revision != "" {
				fmt.Printf("schedule: %s · keep: %d · pre-update snapshot: %s\n", out.Schedule, out.Retention, out.PreUpdateSnapshot)
				if out.NextRunAt != nil {
					fmt.Println("next scheduled run:", out.NextRunAt.Format(time.RFC3339))
				}
				if out.LastSuccess != nil {
					fmt.Println("last success:", out.LastSuccess.FinishedAt.Format(time.RFC3339))
				}
				for _, run := range out.RecentRuns {
					fmt.Printf("%s %s: %s", run.FinishedAt.Format(time.RFC3339), run.Trigger, run.Status)
					if run.SizeBytes != nil {
						fmt.Printf(" (%d bytes)", *run.SizeBytes)
					}
					if run.Error != "" {
						fmt.Printf(" · %s", run.Error)
					}
					if run.Warning != "" {
						fmt.Printf(" · %s", run.Warning)
					}
					fmt.Println()
				}
			}
			return nil
		},
	})
	var wait bool
	var timeout time.Duration
	run := &cobra.Command{
		Use:   "run UUID",
		Short: "Use saved settings; reuse the UUID when retrying the same run",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if wait && timeout <= 0 {
				return usageErr(errors.New("--timeout must be positive"))
			}
			s, err := connect(false)
			if err != nil {
				return err
			}
			out, err := s.api.RunStateBackup(cmd.Context(), args[0])
			if err != nil {
				if stateBackupRefused(err) {
					return err
				}
				return stateBackupUnconfirmed("start could not be confirmed; retry with the same UUID, not a new one")
			}
			if wait && out.Status == "running" {
				ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
				defer cancel()
				out, err = waitStateBackup(ctx, s.api, out)
				if err != nil {
					return err
				}
			}
			return printStateBackupResult(out)
		},
	}
	run.Flags().BoolVar(&wait, "wait", false, "wait for this run's result")
	run.Flags().DurationVar(&timeout, "timeout", 31*time.Minute, "how long --wait waits")
	cmd.AddCommand(run)
	addStateBackupSettings(cmd)
	return cmd
}

func waitStateBackup(ctx context.Context, c *client.Client, out client.StateBackupResult) (client.StateBackupResult, error) {
	delay := 2 * time.Second
	for out.Status == "running" {
		if err := sleepCtx(ctx, delay); err != nil {
			break
		}
		next, err := c.StateBackupStatus(ctx, out.ID)
		if err == nil {
			out, delay = next, 2*time.Second
			continue
		}
		var ae *client.APIError
		if errors.As(err, &ae) {
			if ae.IsRetryable() {
				delay = max(2*time.Second, ae.RetryAfter)
				continue
			}
			if ae.IsUnauthorized() || ae.IsForbidden() {
				return out, err
			}
		}
		break
	}
	if out.Status == "running" {
		return out, stateBackupUnconfirmed("result could not be confirmed; check status with the same UUID")
	}
	return out, nil
}

func printStateBackupResult(out client.StateBackupResult) error {
	if g.asJSON {
		if err := printJSON(out); err != nil {
			return err
		}
	} else {
		fmt.Printf("%s: %s\n", out.ID, out.Status)
	}
	switch out.Status {
	case "failed":
		return &deployflow.Failure{Code: deployflow.ExitFailed, Err: errors.New("state backup failed; see the Krill backups page for details")}
	case "unknown":
		return stateBackupUnconfirmed("state backup outcome unknown; do not treat it as a successful snapshot")
	}
	return nil
}

func stateBackupRefused(err error) bool {
	var ae *client.APIError
	return errors.As(err, &ae) && ae.HTTPStatus >= 400 && ae.HTTPStatus < 500 &&
		ae.HTTPStatus != http.StatusRequestTimeout && ae.HTTPStatus != http.StatusTooManyRequests
}

func stateBackupUnconfirmed(msg string) error {
	return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: errors.New(msg)}
}
