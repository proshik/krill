package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/proshik/krill/internal/krillcli/cliconfig"
	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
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

func protectedInputRequired() error {
	return &deployflow.Failure{Code: deployflow.ExitBusy, Err: errors.New("protected_input_required: use an explicit saved HTTPS context in a trusted, unrecorded foreground terminal without overrides or redirection")}
}

func applyStateBackupTarget(cmd *cobra.Command, target client.StateBackupTarget) error {
	if g.contextName == "" || cmd.Flags().Changed("server") || g.asJSON || !strings.HasPrefix(strings.TrimSpace(target.Recipient), "age1") {
		return protectedInputRequired()
	}
	for _, name := range []string{cliconfig.EnvServer, cliconfig.EnvToken, cliconfig.EnvContext} {
		if _, present := os.LookupEnv(name); present {
			return protectedInputRequired()
		}
	}
	input := os.Stdin
	console, err := input.Stat()
	if err != nil {
		return protectedInputRequired()
	}
	for _, fd := range []*os.File{input, os.Stdout, os.Stderr} {
		info, err := fd.Stat()
		if err != nil || !os.SameFile(console, info) {
			return protectedInputRequired()
		}
		if pgrp, err := unix.IoctlGetInt(int(fd.Fd()), unix.TIOCGPGRP); err != nil || pgrp != unix.Getpgrp() {
			return protectedInputRequired()
		}
	}
	store, err := cliconfig.Load()
	if err != nil {
		return protectedInputRequired()
	}
	insecure, _, err := cliconfig.InsecurePermissions()
	if err != nil || insecure {
		return protectedInputRequired()
	}
	stored, ok := store.Contexts[g.contextName]
	if !ok || stored.Token == "" {
		return protectedInputRequired()
	}
	c, err := client.NewProtectedStateBackupClient(stored.Server, stored.Token, userAgent())
	if err != nil {
		return protectedInputRequired()
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGTSTP)
	defer stop()
	term, err := terminalSettings(ctx, input, "-g")
	if err != nil {
		return protectedInputRequired()
	}
	current, err := c.Overview(ctx)
	if err != nil {
		return err
	}
	preview, err := c.Preview(ctx, current.Revision, target)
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
	defer func() {
		reset, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if _, err := terminalSettings(reset, input, term); err != nil {
			fmt.Fprintln(os.Stderr, "could not restore terminal settings")
		}
	}()
	if _, err := terminalSettings(ctx, input, "icanon", "isig", "-echo", "-echonl"); err != nil {
		return protectedInputRequired()
	}
	fmt.Fprintf(os.Stderr, "Review state backup target for %q (%q), revision %q:\n%s\n", g.contextName, stored.Server, current.Revision, display)
	if current.Enabled {
		fmt.Fprintln(os.Stderr, "Automatic backups are enabled and will use the confirmed target.")
	}
	fmt.Fprintln(os.Stderr, "Input is hidden. Do not proceed in a recorded terminal or an agent session.")
	reader := bufio.NewReaderSize(input, 4096)
	confirm, err := stateBackupTTYLine(ctx, input, reader, "Type confirm to continue: ")
	if err != nil || !bytes.Equal(confirm, []byte("confirm")) {
		clear(confirm)
		return protectedInputRequired()
	}
	clear(confirm)
	access, err := stateBackupTTYLine(ctx, input, reader, "New S3 access key: ")
	if err != nil {
		return protectedInputRequired()
	}
	defer clear(access)
	secret, err := stateBackupTTYLine(ctx, input, reader, "New S3 secret key: ")
	if err != nil {
		return protectedInputRequired()
	}
	defer clear(secret)
	if len(bytes.TrimSpace(access)) == 0 || len(bytes.TrimSpace(secret)) == 0 {
		return protectedInputRequired()
	}
	return stateBackupSaved(c.Apply(ctx, current.Revision, preview, access, secret))
}

func terminalSettings(ctx context.Context, tty *os.File, args ...string) (string, error) {
	stty := "/bin/stty"
	if _, err := os.Stat(stty); err != nil {
		stty = "/usr/bin/stty"
	}
	cmd := exec.CommandContext(ctx, stty, args...)
	cmd.Stdin = tty
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func stateBackupTTYLine(ctx context.Context, tty *os.File, reader *bufio.Reader, prompt string) ([]byte, error) {
	if _, err := fmt.Fprint(os.Stderr, prompt); err != nil {
		return nil, err
	}
	defer fmt.Fprintln(os.Stderr)
	for reader.Buffered() == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fds := []unix.PollFd{{Fd: int32(tty.Fd()), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, 100)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if n > 0 && fds[0].Revents&unix.POLLIN != 0 {
			break
		}
		if n > 0 {
			return nil, errors.New("terminal input closed")
		}
	}
	raw, err := reader.ReadSlice('\n')
	defer clear(raw)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(bytes.TrimSuffix(bytes.TrimSuffix(raw, []byte("\n")), []byte("\r"))), nil
}
