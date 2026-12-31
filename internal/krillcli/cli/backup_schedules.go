package cli

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/spf13/cobra"
)

func newBackupSchedulesCmd() *cobra.Command {
	root := &cobra.Command{Use: "schedules", Short: "Review and configure tenant backup schedules (operator)"}
	root.AddCommand(&cobra.Command{Use: "show KIND ID", Short: "Inspect one configured schedule", Args: usageArgs(cobra.ExactArgs(2)), RunE: func(cmd *cobra.Command, args []string) error {
		id, ok := backupScheduleCLIid(args[1])
		if !ok || !client.ValidBackupScheduleKind(args[0]) {
			return usageErr(errors.New("use an exact backup kind and positive schedule ID"))
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		v, err := s.api.InspectBackupSchedule(cmd.Context(), args[0], id)
		if err != nil {
			return err
		}
		return printJSON(v)
	}}, &cobra.Command{Use: "preview", Short: "Review the exact schedule policy from JSON on stdin", Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error {
		data, err := readDBInstanceInput(cmd.Context(), cmd.InOrStdin())
		if err != nil {
			return err
		}
		defer clear(data)
		if len(data) > 8192 {
			return usageErr(errors.New("schedule request exceeds 8192 bytes"))
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		p, err := s.api.PreviewBackupSchedule(cmd.Context(), data)
		if err != nil {
			return err
		}
		showSchedulePreview(cmd, p)
		return printJSON(p)
	}}, &cobra.Command{Use: "operation ID", Short: "Read a confirmed schedule operation without repeating it", Args: usageArgs(cobra.ExactArgs(1)), RunE: func(cmd *cobra.Command, args []string) error {
		s, err := connect(false)
		if err != nil {
			return err
		}
		out, err := s.api.BackupScheduleOperation(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return printJSON(out)
	}})
	for _, name := range []string{"create", "pause", "resume", "delete"} {
		root.AddCommand(scheduleApplyCommand(name))
	}
	return root
}

func backupScheduleCLIid(text string) (int64, bool) {
	id, err := strconv.ParseInt(text, 10, 64)
	return id, err == nil && id > 0 && strconv.FormatInt(id, 10) == text
}

func showSchedulePreview(cmd *cobra.Command, p client.BackupSchedulePreview) {
	v := p.Policy
	fmt.Fprintf(cmd.ErrOrStderr(), "Action: %s; %s source %d; storage %q, scope %q; keep %d copies.\n", p.Action, v.Kind, v.SourceID, v.Destination, v.Bucket+"/"+v.Scope, v.Retention)
	switch {
	case p.Action == "delete":
		fmt.Fprintln(cmd.ErrOrStderr(), "Removing the configuration does not remove stored copies.")
	case v.Legacy:
		fmt.Fprintln(cmd.ErrOrStderr(), "Cleanup is skipped for unverified legacy storage; space use may grow.")
	default:
		fmt.Fprintln(cmd.ErrOrStderr(), "Successful manual runs apply retention too, even while paused or manual-only.")
	}
}

func scheduleApplyCommand(name string) *cobra.Command {
	args, use := cobra.NoArgs, name
	if name == "delete" {
		args, use = cobra.ExactArgs(1), name+" CONFIRM_ID"
	}
	return &cobra.Command{Use: use, Short: "Apply a reviewed schedule preview from stdin (operator)", Args: usageArgs(args), RunE: func(cmd *cobra.Command, pos []string) error {
		data, err := readDBInstanceInput(cmd.Context(), cmd.InOrStdin())
		if err != nil {
			return err
		}
		defer clear(data)
		p, ok := client.DecodeBackupSchedulePreview(data)
		if !ok || len(data) > 16384 {
			return usageErr(errors.New("expected the complete schedule preview on stdin"))
		}
		switch name {
		case "create":
			ok = p.Action == "create"
		case "pause", "resume":
			ok = p.Action == "enabled" && p.Policy.Enabled == (name == "resume")
		case "delete":
			id, valid := backupScheduleCLIid(pos[0])
			ok = valid && p.Action == "delete" && p.Policy.ID == id
		}
		if !ok {
			return usageErr(errors.New("preview does not match the requested schedule action"))
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		showSchedulePreview(cmd, p)
		out, err := s.api.ApplyBackupSchedule(cmd.Context(), p)
		if errors.Is(err, client.ErrSubmissionUnknown) {
			return fmt.Errorf("%w: read backups schedules operation %s before taking any further action", err, p.OperationID)
		}
		if err != nil {
			return err
		}
		if err := printJSON(out); err != nil {
			return err
		}
		if out.Scheduler == "pending" {
			return fmt.Errorf("policy saved; scheduler unconfirmed. Do not repeat the write: %w", client.ErrBackupScheduleUnknown)
		}
		return nil
	}}
}
