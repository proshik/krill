package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

func newNotificationsCmd() *cobra.Command {
	root := &cobra.Command{Use: "notifications", Short: "Read and manage the organization's Telegram notifications"}
	root.AddCommand(
		notificationRead("status", "Read ordinary notification policy", (*client.Client).Notifications),
		notificationRead("preview", "Read ordinary digest readiness without sending", (*client.Client).NotificationPreview),
		notificationRead("infrastructure", "Read operator-only infrastructure settings", (*client.Client).NotificationInfrastructure),
		notificationPolicyCmd(), notificationInfrastructureCmd(), notificationReceiptCmd(),
	)
	for _, kind := range []string{"pair", "enable-infrastructure", "test", "digest", "infrastructure-digest"} {
		root.AddCommand(notificationProtectedCmd(kind))
	}
	return root
}

func notificationRead[T any](use, help string, call func(*client.Client, context.Context) (T, error)) *cobra.Command {
	return &cobra.Command{Use: use, Short: help, Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := connect(false)
		if err != nil {
			return err
		}
		out, err := call(s.api, cmd.Context())
		if err != nil {
			return notificationCLIError(err, false)
		}
		return printJSON(out)
	}}
}

func notificationPolicyCmd() *cobra.Command {
	return &cobra.Command{Use: "save", Short: "Save a complete ordinary policy JSON object from stdin (live operator)", Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error {
		input := cmd.InOrStdin()
		if f, ok := input.(*os.File); ok {
			input = notificationInput{ctx: cmd.Context(), file: f}
		}
		raw, err := io.ReadAll(io.LimitReader(input, 4097))
		if err != nil {
			return &deployflow.Failure{Code: deployflow.ExitBusy, Err: errors.New("could not read notification policy")}
		}
		defer clear(raw)
		in, err := client.DecodeNotificationPolicy(raw)
		if err != nil {
			return &deployflow.Failure{Code: deployflow.ExitBusy, Err: err}
		}
		if err = cmd.Context().Err(); err != nil {
			return err
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		out, err := s.api.SaveNotifications(cmd.Context(), in)
		if err != nil {
			return notificationCLIError(err, true)
		}
		return printJSON(out)
	}}
}

type notificationInput struct {
	ctx  context.Context
	file *os.File
}

func (r notificationInput) Read(p []byte) (int, error) {
	fds := []unix.PollFd{{Fd: int32(r.file.Fd()), Events: unix.POLLIN}}
	for {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		n, err := unix.Poll(fds, 100)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n == 0 {
			continue
		}
		if fds[0].Revents&(unix.POLLIN|unix.POLLHUP) == 0 {
			return 0, errors.New("notification input is not readable")
		}
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		return r.file.Read(p)
	}
}

type notificationFlagValue interface {
	String() string
	Type() string
	Set(string) error
}

type notificationSingleFlag struct {
	notificationFlagValue
	name string
	seen bool
}

func (f *notificationSingleFlag) Set(value string) error {
	if f.seen {
		return fmt.Errorf("--%s may not be repeated", f.name)
	}
	f.seen = true
	return f.notificationFlagValue.Set(value)
}

func notificationFlagOnce(cmd *cobra.Command, name string) {
	f := cmd.Flags().Lookup(name)
	f.Value = &notificationSingleFlag{notificationFlagValue: f.Value, name: name}
}

func notificationInfrastructureCmd() *cobra.Command {
	var rev, disk, mem, enabled string
	cmd := &cobra.Command{Use: "save-infrastructure", Short: "Update thresholds or disable infrastructure delivery (live operator)", Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error {
		r, rerr := strconv.ParseInt(rev, 10, 64)
		d, derr := strconv.ParseInt(disk, 10, 16)
		m, merr := strconv.ParseInt(mem, 10, 16)
		if rerr != nil || r < 0 || strconv.FormatInt(r, 10) != rev || derr != nil || d < 50 || d > 99 || strconv.FormatInt(d, 10) != disk || merr != nil || m < 50 || m > 200 || strconv.FormatInt(m, 10) != mem || (enabled != "true" && enabled != "false") {
			return &deployflow.Failure{Code: deployflow.ExitBusy, Err: errors.New("invalid infrastructure settings")}
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		out, err := s.api.SaveNotificationInfrastructure(cmd.Context(), client.NotificationInfrastructure{Revision: r, Enabled: enabled == "true", DiskThreshold: int16(d), MemoryThreshold: int16(m)})
		if err != nil {
			return notificationCLIError(err, true)
		}
		return printJSON(out)
	}}
	f := cmd.Flags()
	f.StringVar(&rev, "revision", "", "current revision")
	f.StringVar(&disk, "disk-threshold", "", "disk percentage, 50–99")
	f.StringVar(&mem, "memory-threshold", "", "memory percentage, 50–200")
	f.StringVar(&enabled, "enabled", "", "true to keep infrastructure enabled, false to disable")
	for _, flag := range []string{"revision", "disk-threshold", "memory-threshold", "enabled"} {
		notificationFlagOnce(cmd, flag)
		_ = cmd.MarkFlagRequired(flag)
	}
	return cmd
}

func notificationProtectedCmd(kind string) *cobra.Command {
	var previewOnly bool
	cmd := &cobra.Command{Use: kind, Short: "Privately review this operation in a trusted terminal (live operator)", Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error {
		return withProtectedInput(cmd, func(ctx context.Context, c *client.Client, read func(string) ([]byte, error)) error {
			tty, err := os.OpenFile("/dev/tty", os.O_WRONLY, 0)
			if err != nil {
				return protectedInputRequired()
			}
			defer tty.Close()
			v, err := c.Notifications(ctx)
			if err != nil {
				return notificationCLIError(err, false)
			}
			chat, err := read("Enter the exact chat ID (hidden): ")
			if err != nil {
				return protectedInputRequired()
			}
			defer clear(chat)
			if len(chat) == 0 || len(chat) > 20 {
				return protectedInputRequired()
			}
			var bot []byte
			if kind == "pair" {
				bot, err = read("Enter bot token (hidden): ")
				if err != nil {
					return protectedInputRequired()
				}
				defer clear(bot)
				if len(bot) == 0 || len(bot) > 160 {
					return protectedInputRequired()
				}
			}
			if ctx.Err() != nil {
				return protectedInputRequired()
			}
			plan, err := c.PrepareNotification(ctx, kind, v.Revision, chat, bot)
			if err != nil {
				return notificationCLIError(err, false)
			}
			if kind == "pair" {
				if _, err = fmt.Fprintln(tty, "This replaces the exact pair you entered and turns off infrastructure delivery until confirmed again."); err != nil {
					return protectedInputRequired()
				}
			} else if _, err = fmt.Fprintln(tty, "The saved recipient matches the exact chat ID you entered."); err != nil {
				return protectedInputRequired()
			}
			for i, part := range plan.Parts {
				if _, err = fmt.Fprintf(tty, "Part %d of %d:\n%s\n", i+1, len(plan.Parts), part); err != nil {
					return protectedInputRequired()
				}
			}
			if previewOnly {
				return nil
			}
			if _, err = fmt.Fprintf(tty, "Operation: %s\n", plan.ID); err != nil {
				return protectedInputRequired()
			}
			confirm, err := read("Type confirm to proceed: ")
			defer clear(confirm)
			if err != nil || !bytes.Equal(confirm, []byte("confirm")) || ctx.Err() != nil {
				return protectedInputRequired()
			}
			receipt, err := c.ConfirmNotification(ctx, plan)
			if err != nil {
				return notificationCLIError(err, true)
			}
			return notificationCLIReceipt(tty, receipt)
		})
	}}
	cmd.Flags().BoolVar(&previewOnly, "preview-only", false, "show the private review without confirming or sending")
	notificationFlagOnce(cmd, "preview-only")
	return cmd
}

func notificationReceiptCmd() *cobra.Command {
	return &cobra.Command{Use: "receipt", Short: "Privately read a previously approved operation without repeating it", Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error {
		return withProtectedInput(cmd, func(ctx context.Context, c *client.Client, read func(string) ([]byte, error)) error {
			id, err := read("Enter the operation reference: ")
			defer clear(id)
			if err != nil || ctx.Err() != nil {
				return protectedInputRequired()
			}
			result, err := c.NotificationReceipt(ctx, string(id))
			if err != nil {
				return notificationCLIError(err, false)
			}
			return notificationCLIReceipt(os.Stdout, result)
		})
	}}
}

func notificationCLIReceipt(w io.Writer, v client.NotificationReceipt) error {
	if _, err := fmt.Fprintf(w, "%s: %d/%d parts accepted\n", v.State, v.Accepted, v.Parts); err != nil {
		return notificationCLIError(client.ErrSubmissionUnknown, true)
	}
	switch v.State {
	case "saved", "sent":
		return nil
	case "pending", "unknown":
		return notificationCLIError(client.ErrSubmissionUnknown, true)
	default:
		return &deployflow.Failure{Code: deployflow.ExitBusy, Err: errors.New("delivery was not fully accepted; do not resend automatically")}
	}
}

func notificationCLIError(err error, write bool) error {
	if errors.Is(err, client.ErrSubmissionUnknown) {
		if write {
			return stateBackupUnconfirmed("notification outcome unconfirmed; reread settings or the operation receipt before trying anything else")
		}
		return stateBackupUnconfirmed("notification response unconfirmed")
	}
	return err
}
