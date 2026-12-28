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
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := connect(false)
			if err != nil {
				return err
			}
			if !client.WellFormedRef(args[0]) {
				return usageErr(errors.New("APP must be an ID or project/environment/app"))
			}
			// An inherited stdin pipe may not support deadlines. Let the CLI exit
			// on the first interrupt even if the writer never closes the pipe.
			input := make(chan []byte, 1)
			in := cmd.InOrStdin()
			go func() {
				b, err := io.ReadAll(io.LimitReader(in, client.RuntimeBodyLimit+1))
				if err != nil {
					b = nil
				}
				input <- b
			}()
			var raw []byte
			select {
			case <-cmd.Context().Done():
				return cmd.Context().Err()
			case raw = <-input:
			}
			out, err := s.api.SaveRuntime(cmd.Context(), args[0], section, raw)
			if err != nil {
				return err
			}
			return printJSON(out)
		},
	}
}
