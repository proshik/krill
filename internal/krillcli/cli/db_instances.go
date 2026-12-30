package cli

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/spf13/cobra"
)

func dbInstanceCommands() []*cobra.Command {
	out := []*cobra.Command{
		dbInstanceCommand("db-instances", "List database instances (optional after ID)", cobra.MaximumNArgs(1)),
		dbInstanceCommand("db-instance ID", "Read a database instance and its known consumers", cobra.ExactArgs(1)),
		dbInstanceCommand("db-instance-placement ID", "Read exact database instance placement (operator)", cobra.ExactArgs(1)),
		dbInstanceCommand("db-instance-diagnostics ID", "Read safe diagnostics and the current revision (operator)", cobra.ExactArgs(1)),
		dbInstanceCommand("db-instance-operation ID REQUEST_ID", "Read a database instance receipt (operator)", cobra.ExactArgs(2)),
		dbInstanceCommand("create-db-instance", "Create an internal database instance record (operator; confirmed JSON stdin)", cobra.NoArgs),
	}
	for _, action := range []string{"deploy", "start", "stop"} {
		out = append(out, dbInstanceCommand(action+"-db-instance ID", "Submit database instance "+action+" (operator; confirmed JSON stdin; no automatic retry)", cobra.ExactArgs(1)))
	}
	return out
}

func dbInstanceCommand(use, help string, args cobra.PositionalArgs) *cobra.Command {
	return &cobra.Command{Use: use, Short: help, Args: usageArgs(args), RunE: func(cmd *cobra.Command, args []string) error {
		var id int64
		if len(args) > 0 {
			var err error
			id, err = strconv.ParseInt(args[0], 10, 64)
			if err != nil || id <= 0 {
				return usageErr(errors.New("expected a positive database instance ID"))
			}
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		ctx := cmd.Context()
		var out any
		switch cmd.Name() {
		case "db-instances":
			out, err = s.api.ListDBInstances(ctx, id)
		case "db-instance":
			out, err = s.api.GetDBInstance(ctx, id)
		case "db-instance-placement":
			out, err = s.api.DBInstancePlacement(ctx, id)
		case "db-instance-diagnostics":
			out, err = s.api.DBInstanceDiagnostics(ctx, id)
		case "db-instance-operation":
			out, err = s.api.GetDBInstanceOperation(ctx, id, args[1])
		default:
			raw, readErr := readDBInstanceInput(ctx, cmd.InOrStdin())
			if readErr != nil {
				return readErr
			}
			if cmd.Name() == "create-db-instance" {
				out, err = s.api.CreateDBInstance(ctx, raw)
			} else {
				out, err = s.api.RunDBInstanceOperation(ctx, id, strings.TrimSuffix(cmd.Name(), "-db-instance"), raw)
			}
		}
		if receipt, ok := out.(client.DBInstanceReceipt); ok && err == nil {
			switch receipt.State {
			case "accepted", "unknown":
				err = client.ErrDBInstanceOutcomeUnknown
			case "failed":
				err = errors.New("database instance operation failed; check the operation receipt")
			}
		}
		if errors.Is(err, client.ErrDBInstanceOutcomeUnknown) {
			return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: err}
		}
		if err != nil {
			return err
		}
		return printJSON(out)
	}}
}

func readDBInstanceInput(ctx context.Context, reader io.Reader) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type result struct {
		data []byte
		err  error
	}
	// Inherited stdin can block waiting for EOF even after the command is canceled.
	input := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(reader, client.RuntimeBodyLimit+1))
		input <- result{data, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-input:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.err != nil || len(r.data) == 0 || len(r.data) > client.RuntimeBodyLimit {
			return nil, usageErr(errors.New("expected a bounded confirmed JSON request on stdin"))
		}
		return r.data, nil
	}
}
