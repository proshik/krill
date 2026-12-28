package cli

import (
	"errors"
	"io"

	"github.com/spf13/cobra"

	"github.com/proshik/krill/internal/krillcli/client"
)

func newRuntimeCmd(name, section, help string) *cobra.Command {
	return &cobra.Command{
		Use:   name + " APP",
		Short: help + " (JSON from stdin; no deploy)",
		Long:  help + ". Pass the REST JSON body on stdin including expected_revision from config. Prints the new revision as JSON. Does not deploy. Never refresh the revision automatically.",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE:  draftCommand(section),
	}
}

func draftCommand(section string) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		s, err := connect(false)
		if err != nil {
			return err
		}
		ref := args[0]
		if !client.WellFormedRef(ref) {
			return usageErr(errors.New("APP must be an ID or project/environment/app"))
		}
		// An inherited pipe may not support deadlines. Let the process exit on
		// the first interrupt even if the writer never closes stdin.
		input := make(chan []byte, 1)
		in := cmd.InOrStdin()
		go func() {
			raw, err := io.ReadAll(io.LimitReader(in, client.RuntimeBodyLimit+1))
			if err != nil {
				raw = nil
			}
			input <- raw
		}()
		ctx := cmd.Context()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case raw := <-input:
			var out any
			switch section {
			case "placement":
				out, err = s.api.SavePlacement(ctx, ref, raw)
			case "resources":
				out, err = s.api.SaveResources(ctx, ref, raw)
			default:
				out, err = s.api.SaveRuntime(ctx, ref, section, raw)
			}
			if err != nil {
				return err
			}
			return printJSON(out)
		}
	}
}
