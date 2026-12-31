package cli

import (
	"context"
	"errors"
	"io"
	"strconv"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/spf13/cobra"
)

func membersID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != s {
		return 0, usageErr(errors.New("expected a positive decimal membership ID"))
	}
	return id, nil
}

func addMembersCommands(root *cobra.Command) {
	group := &cobra.Command{Use: "members", Short: "List or manage organization memberships with explicit access"}
	var after []string
	list := &cobra.Command{Use: "list", Short: "List a page of organization membership IDs and roles", Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error {
		var cursor int64
		switch len(after) {
		case 0:
		case 1:
			var err error
			cursor, err = membersID(after[0])
			if err != nil {
				return err
			}
		default:
			return usageErr(errors.New("--after may be specified only once"))
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		out, err := s.api.Members(cmd.Context(), cursor)
		if err != nil {
			return err
		}
		return printJSON(out)
	}}
	list.Flags().StringArrayVar(&after, "after", nil, "continue after the returned next_after member ID")
	group.AddCommand(list, memberWriteCommand("add", "add", "Accept a confirmed join request from JSON stdin", false), memberWriteCommand("set-role MEMBER_ID", "set-role", "Change a member role from JSON stdin; elevated tokens are revoked", true), memberWriteCommand("remove MEMBER_ID", "remove", "Remove a member using JSON stdin; all their organization tokens are revoked", true))
	root.AddCommand(group)
}

func memberWriteCommand(use, action, help string, needsID bool) *cobra.Command {
	n := 0
	if needsID {
		n = 1
	}
	return &cobra.Command{Use: use, Short: help, Args: usageArgs(cobra.ExactArgs(n)), RunE: func(cmd *cobra.Command, args []string) error {
		var id int64
		var err error
		if needsID {
			id, err = membersID(args[0])
			if err != nil {
				return err
			}
		}
		body, err := readMemberStdin(cmd.Context(), cmd.InOrStdin())
		if err != nil {
			return err
		}
		if err := cmd.Context().Err(); err != nil {
			return err
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		out, err := s.api.ChangeMember(cmd.Context(), action, id, body)
		if errors.Is(err, client.ErrMemberOutcomeUnknown) {
			return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: err}
		}
		if err != nil {
			return err
		}
		return printJSON(out)
	}}
}

func readMemberStdin(ctx context.Context, r io.Reader) ([]byte, error) {
	type input struct {
		raw []byte
		err error
	}
	done := make(chan input, 1)
	// An inherited stdin may block until EOF even after the CLI is interrupted.
	go func() { data, err := io.ReadAll(io.LimitReader(r, client.MemberBodyLimit+1)); done <- input{data, err} }()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case got := <-done:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if got.err != nil || len(got.raw) > client.MemberBodyLimit {
			return nil, usageErr(errors.New("expected bounded membership JSON on stdin"))
		}
		return got.raw, nil
	}
}
