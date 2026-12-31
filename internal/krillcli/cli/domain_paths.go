package cli

import (
	"errors"
	"io"
	"strconv"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/spf13/cobra"
)

func newDomainPathsCmd() *cobra.Command {
	return &cobra.Command{Use: "domain-paths APP HOST", Short: "Read the saved domain assignment and revision", Args: usageArgs(cobra.ExactArgs(2)), RunE: func(cmd *cobra.Command, args []string) error {
		s, err := connect(false)
		if err != nil {
			return err
		}
		out, err := s.api.DomainAssignment(cmd.Context(), args[0], args[1])
		if err != nil {
			return err
		}
		return printJSON(out)
	}}
}

func newSetDomainPathsCmd() *cobra.Command {
	return &cobra.Command{Use: "set-domain-paths APP", Short: "Replace all paths on an exact domain assignment (operator, JSON stdin)", Args: usageArgs(cobra.ExactArgs(1)), RunE: func(cmd *cobra.Command, args []string) error {
		type input struct {
			raw []byte
			err error
		}
		ctx := cmd.Context()
		if err := ctx.Err(); err != nil {
			return err
		}
		done := make(chan input, 1)
		go func() {
			raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), client.DomainAssignmentBodyLimit+1))
			done <- input{raw, err}
		}()
		var got input
		select {
		case <-ctx.Done():
			return ctx.Err()
		case got = <-done:
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if got.err != nil || len(got.raw) == 0 || len(got.raw) > client.DomainAssignmentBodyLimit {
			return usageErr(errors.New("expected a complete bounded JSON request on stdin"))
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		out, err := s.api.ReplaceDomainPaths(ctx, args[0], got.raw)
		if err != nil {
			return domainWriteError(err)
		}
		return printJSON(out)
	}}
}

type singleDomainFlag struct {
	value string
	set   bool
}

func (f *singleDomainFlag) Type() string   { return "string" }
func (f *singleDomainFlag) String() string { return f.value }
func (f *singleDomainFlag) Set(value string) error {
	if f.set {
		return errors.New("domain assignment flags may only be supplied once")
	}
	f.value, f.set = value, true
	return nil
}

func newDetachDomainCmd() *cobra.Command {
	var domain, revision, confirm singleDomainFlag
	cmd := &cobra.Command{Use: "detach-domain APP HOST", Short: "Detach a confirmed secondary domain assignment (operator)", Args: usageArgs(cobra.ExactArgs(2)), RunE: func(cmd *cobra.Command, args []string) error {
		id, err := strconv.ParseInt(domain.value, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != domain.value || revision.value == "" || confirm.value != args[1] {
			return usageErr(errors.New("expected --expected-domain-id, --expected-revision and --confirm-host matching the exact assignment"))
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		out, err := s.api.DetachDomain(cmd.Context(), args[0], client.DomainDetachIntent{Host: args[1], DomainID: id, Revision: revision.value, ConfirmHost: confirm.value})
		if err != nil {
			return domainWriteError(err)
		}
		return printJSON(out)
	}}
	cmd.Flags().Var(&domain, "expected-domain-id", "exact domain assignment id")
	cmd.Flags().Var(&revision, "expected-revision", "revision from domain-paths; do not refresh automatically")
	cmd.Flags().Var(&confirm, "confirm-host", "exact host confirmed for removal")
	return cmd
}

func domainWriteError(err error) error {
	if errors.Is(err, client.ErrDomainAssignmentUnknown) {
		return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: err}
	}
	return err
}
