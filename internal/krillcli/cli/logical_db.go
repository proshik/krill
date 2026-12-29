package cli

import (
	"errors"
	"io"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/proshik/krill/internal/krillcli/client"
)

func logicalDBCommand(use, help string, n int) *cobra.Command {
	return &cobra.Command{Use: use, Short: help, Args: usageArgs(cobra.ExactArgs(n)), RunE: func(cmd *cobra.Command, args []string) error {
		s, err := connect(false)
		if err != nil {
			return err
		}
		ctx := cmd.Context()
		var out any
		switch cmd.Name() {
		case "databases":
			out, err = s.api.ListDatabases(ctx, args[0])
		case "database", "database-stats":
			id, parseErr := strconv.ParseInt(args[1], 10, 64)
			if parseErr != nil || id <= 0 {
				return usageErr(errors.New("expected a positive database ID"))
			}
			if cmd.Name() == "database" {
				out, err = s.api.GetDatabase(ctx, args[0], id)
			} else {
				out, err = s.api.DatabaseStats(ctx, args[0], id)
			}
		case "db-links":
			out, err = s.api.ListDBLinks(ctx, args[0])
		case "unlink-database":
			raw, readErr := io.ReadAll(io.LimitReader(cmd.InOrStdin(), client.RuntimeBodyLimit+1))
			if readErr != nil {
				return usageErr(errors.New("cannot read unlink request"))
			}
			out, err = s.api.UnlinkDatabase(ctx, args[0], raw)
		}
		if err != nil {
			return err
		}
		return printJSON(out)
	}}
}
