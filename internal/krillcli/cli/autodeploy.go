package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/spf13/cobra"
)

func newAutoDeployCmd(write bool) *cobra.Command {
	name, description := "autodeploy", "Read the saved auto-deploy status and revision"
	if write {
		name, description = "set-autodeploy", "Set the confirmed auto-deploy state (operator, exact JSON on stdin)"
	}
	return &cobra.Command{
		Use: name + " APP", Short: description, Args: usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := connect(false)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if !write {
				out, err := s.api.AppAutoDeploy(ctx, args[0])
				if err != nil {
					return err
				}
				return printJSON(out)
			}
			input := make(chan []byte, 1)
			go func() {
				raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), client.AutoDeployBodyLimit+1))
				if err != nil {
					raw = nil
				}
				input <- raw
			}()
			var raw []byte
			select {
			case <-ctx.Done():
				return ctx.Err()
			case raw = <-input:
			}
			defer clear(raw)
			if err := ctx.Err(); err != nil {
				return err
			}
			out, err := s.api.SetAppAutoDeploy(ctx, args[0], raw)
			if err != nil {
				return autoDeployWriteError(err)
			}
			return printJSON(out)
		},
	}
}

func newAutoDeployCredentialCmd() *cobra.Command {
	return &cobra.Command{
		Use: "set-autodeploy-secret APP", Short: "Set or replace the credential of a disabled hook in a protected terminal (operator and org owner)",
		Args: usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withProtectedInput(cmd, func(ctx context.Context, c *client.Client, read func(string) ([]byte, error)) error {
				state, err := c.AppAutoDeploy(ctx, args[0])
				if err != nil {
					return err
				}
				if state.Enabled {
					return &deployflow.Failure{Code: deployflow.ExitBusy, Err: errors.New("disable auto-deploy before changing the credential")}
				}
				action := "Install the first credential"
				if state.CredentialConfigured {
					action = "Replace the credential; the old credential will stop working"
				}
				fmt.Fprintf(os.Stderr, "%s for app %d (%s) on %q, context %q. The hook will stay off.\n", action, state.AppID, state.Kind, c.Server(), g.contextName)
				fmt.Fprintln(os.Stderr, "Prepare protected delivery to the recipient and generate 32 random bytes as 64 hexadecimal characters in your password manager. Do not use a recorded or agent terminal.")
				confirm, err := read("Type confirm when protected delivery is ready: ")
				approved := err == nil && bytes.Equal(confirm, []byte("confirm"))
				clear(confirm)
				if !approved {
					return protectedInputRequired()
				}
				value, err := read("New webhook credential: ")
				defer clear(value)
				if err != nil || ctx.Err() != nil {
					return protectedInputRequired()
				}
				if err := c.SetAutoDeployCredential(ctx, state, value); err != nil {
					return autoDeployWriteError(err)
				}
				fmt.Fprintln(os.Stdout, "Webhook credential saved; auto-deploy is still off.")
				return nil
			})
		},
	}
}

func autoDeployWriteError(err error) error {
	if errors.Is(err, client.ErrAutoDeployOutcomeUnknown) {
		return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: err}
	}
	return err
}
