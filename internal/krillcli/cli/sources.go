package cli

import (
	"errors"
	"io"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
)

func newSourceCmd(name, target, help string) *cobra.Command {
	return &cobra.Command{
		Use: name + " " + target, Short: help, Args: usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref := args[0]
			var envID uint64
			if name == "create-git-app" {
				var err error
				envID, err = strconv.ParseUint(ref, 10, 63)
				if err != nil || envID == 0 {
					return usageErr(errors.New("ENV_ID must be a positive environment id"))
				}
			} else if !client.WellFormedRef(ref) {
				return usageErr(errors.New("APP must be an ID or project/environment/app"))
			}
			s, err := connect(false)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if name == "source" {
				out, err := s.api.AppSource(ctx, ref)
				if err != nil {
					return err
				}
				return printJSON(out)
			}
			input := make(chan []byte, 1)
			go func() {
				raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), client.RuntimeBodyLimit+1))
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
			var out any
			if name == "create-git-app" {
				out, err = s.api.CreateGitApp(ctx, int64(envID), raw)
			} else {
				out, err = s.api.SaveAppSource(ctx, ref, raw)
			}
			if errors.Is(err, client.ErrSourceOutcomeUnknown) {
				return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: err}
			}
			if err != nil {
				return err
			}
			return printJSON(out)
		},
	}
}
