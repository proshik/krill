package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/spf13/cobra"
)

type stateBackupRetentionFlag struct {
	value *int
	seen  bool
}

func (v *stateBackupRetentionFlag) String() string { return strconv.Itoa(*v.value) }
func (*stateBackupRetentionFlag) Type() string     { return "int" }
func (v *stateBackupRetentionFlag) Set(text string) error {
	if v.seen {
		return errors.New("retention must not be repeated")
	}
	n, err := strconv.ParseUint(text, 10, strconv.IntSize-1)
	if err != nil {
		return errors.New("retention must be a base-10 integer")
	}
	*v.value, v.seen = int(n), true
	return nil
}

func addStateBackupSettings(cmd *cobra.Command) {
	var rev, schedule string
	var retention int
	policy := &cobra.Command{Use: "settings", Short: "Save backup schedule and retention without changing storage", Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := connect(false)
			if err != nil {
				return err
			}
			return stateBackupSaved(s.api.SetStateBackupPolicy(cmd.Context(), rev, schedule, retention))
		}}
	policy.Flags().StringVar(&rev, "revision", "", "revision from state-backup status --json")
	policy.Flags().StringVar(&schedule, "schedule", "", "cron expression, or off")
	policy.Flags().Var(&stateBackupRetentionFlag{value: &retention}, "retention", "number of backups to keep (1–1000)")
	for _, flag := range []string{"revision", "schedule", "retention"} {
		_ = policy.MarkFlagRequired(flag)
	}
	cmd.AddCommand(policy, stateBackupEnabledCommand(false), stateBackupEnabledCommand(true), stateBackupTargetCommand())
}

func stateBackupEnabledCommand(enabled bool) *cobra.Command {
	name, help := "pause", "Pause scheduled backups and skip the pre-update snapshot; manual runs remain available"
	if enabled {
		name, help = "resume", "Resume scheduled backups and pre-update snapshots"
	}
	var rev string
	var confirm bool
	cmd := &cobra.Command{Use: name, Short: help, Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := connect(false)
			if err != nil {
				return err
			}
			return stateBackupSaved(s.api.SetStateBackupEnabled(cmd.Context(), rev, enabled, confirm))
		}}
	cmd.Flags().StringVar(&rev, "revision", "", "revision from state-backup status --json")
	_ = cmd.MarkFlagRequired("revision")
	if !enabled {
		cmd.Flags().BoolVar(&confirm, "confirm-skip-snapshot", false, "acknowledge that an update will not take a snapshot while paused")
	}
	return cmd
}

func stateBackupSaved(err error) error {
	if err != nil {
		if !stateBackupRefused(err) {
			return stateBackupUnconfirmed("settings were not confirmed; read state-backup status before trying again")
		}
		return err
	}
	if g.asJSON {
		return printJSON(map[string]string{"status": "saved"})
	}
	fmt.Println("state backup settings saved")
	return nil
}

func stateBackupTargetCommand() *cobra.Command {
	target := client.StateBackupTarget{Retention: 14}
	cmd := &cobra.Command{Use: "target", Short: "Confirm a state backup target and enter a new S3 key pair in a trusted terminal", Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error { return applyStateBackupTarget(cmd, target) }}
	f := cmd.Flags()
	f.StringVar(&target.Endpoint, "endpoint", "", "S3 endpoint, or empty for AWS")
	f.StringVar(&target.Bucket, "bucket", "", "S3 bucket")
	f.StringVar(&target.Region, "region", "us-east-1", "S3 region")
	f.StringVar(&target.Prefix, "prefix", "", "separate object prefix for this installation")
	f.StringVar(&target.Recipient, "recipient", "", "public age1 recipient only")
	f.StringVar(&target.Schedule, "schedule", "off", "cron expression, or off")
	f.Var(&stateBackupRetentionFlag{value: &target.Retention}, "retention", "number of backups to keep (1–1000)")
	_ = cmd.MarkFlagRequired("bucket")
	_ = cmd.MarkFlagRequired("recipient")
	return cmd
}

func applyStateBackupTarget(cmd *cobra.Command, target client.StateBackupTarget) error {
	if !strings.HasPrefix(strings.TrimSpace(target.Recipient), "age1") {
		return protectedInputRequired()
	}
	return withProtectedInput(cmd, func(ctx context.Context, c *client.Client, read func(string) ([]byte, error)) error {
		current, err := c.StateBackupOverview(ctx)
		if err != nil {
			return err
		}
		preview, err := c.PreviewStateBackupTarget(ctx, current.Revision, target)
		if errors.Is(err, client.ErrSubmissionUnknown) {
			return stateBackupUnconfirmed("could not verify the state backup preview; no target was submitted")
		}
		if err != nil {
			return err
		}
		display, err := json.MarshalIndent(preview.Target, "", "  ")
		if err != nil {
			return protectedInputRequired()
		}
		fmt.Fprintf(os.Stderr, "Review state backup target for %q (%q), revision %q:\n%s\n", g.contextName, c.Server(), current.Revision, display)
		if current.Enabled {
			fmt.Fprintln(os.Stderr, "Automatic backups are enabled and will use the confirmed target.")
		}
		fmt.Fprintln(os.Stderr, "Input is hidden. Do not proceed in a recorded terminal or an agent session.")
		confirm, err := read("Type confirm to continue: ")
		if err != nil || !bytes.Equal(confirm, []byte("confirm")) {
			clear(confirm)
			return protectedInputRequired()
		}
		clear(confirm)
		access, err := read("New S3 access key: ")
		if err != nil {
			return protectedInputRequired()
		}
		defer clear(access)
		secret, err := read("New S3 secret key: ")
		if err != nil {
			return protectedInputRequired()
		}
		defer clear(secret)
		if len(bytes.TrimSpace(access)) == 0 || len(bytes.TrimSpace(secret)) == 0 {
			return protectedInputRequired()
		}
		return stateBackupSaved(c.ApplyStateBackupTarget(ctx, current.Revision, preview, access, secret))
	})
}
