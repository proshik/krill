package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/proshik/krill/internal/krillcli/cliconfig"
	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"
)

func protectedInputRequired() error {
	return &deployflow.Failure{Code: deployflow.ExitBusy, Err: errors.New("protected_input_required: use an explicit saved HTTPS context in a trusted, unrecorded foreground terminal without overrides or redirection")}
}

func withProtectedInput(cmd *cobra.Command, run func(context.Context, *client.Client, func(string) ([]byte, error)) error) error {
	if g.contextName == "" || cmd.Flags().Changed("server") || g.asJSON {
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
	c, err := client.NewProtectedClient(stored.Server, stored.Token, userAgent())
	if err != nil {
		return protectedInputRequired()
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGTSTP)
	defer stop()
	term, err := terminalSettings(ctx, input, "-g")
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
	reader := bufio.NewReaderSize(input, 4096)
	return run(ctx, c, func(prompt string) ([]byte, error) {
		return protectedTTYLine(ctx, input, reader, prompt)
	})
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

func protectedTTYLine(ctx context.Context, tty *os.File, reader *bufio.Reader, prompt string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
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
			if _, err := reader.Peek(1); err != nil {
				return nil, err
			}
		} else if n > 0 {
			return nil, errors.New("terminal input closed")
		}
	}
	// A canonical TTY can return a partial line on Ctrl-D. Never block on a second read outside Poll.
	buf, err := reader.Peek(reader.Buffered())
	if err != nil || bytes.IndexByte(buf, '\n') < 0 {
		clear(buf)
		return nil, errors.New("incomplete terminal input")
	}
	raw, err := reader.ReadSlice('\n')
	defer clear(raw)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return bytes.Clone(bytes.TrimSuffix(bytes.TrimSuffix(raw, []byte("\n")), []byte("\r"))), nil
}
