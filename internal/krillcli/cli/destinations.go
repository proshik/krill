package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/spf13/cobra"
)

var destinationDecimal = regexp.MustCompile(`^[1-9][0-9]*$`)
var destinationRevision = regexp.MustCompile(`^[0-9a-f]{64}$`)

type repeatedDestinationFlag string

func (e repeatedDestinationFlag) Error() string { return "--" + string(e) + " must not be repeated" }

type destinationFlag struct {
	name  string
	value *string
	seen  bool
}

func (f *destinationFlag) String() string { return *f.value }
func (*destinationFlag) Type() string     { return "string" }
func (f *destinationFlag) Set(value string) error {
	if f.seen {
		return repeatedDestinationFlag(f.name)
	}
	*f.value, f.seen = value, true
	return nil
}

func bindDestinationFlag(cmd *cobra.Command, value *string, name, help string) {
	cmd.Flags().Var(&destinationFlag{name: name, value: value}, name, help)
}

func destinationArgID(raw string) (int64, error) {
	if destinationDecimal.MatchString(raw) {
		if id, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return id, nil
		}
	}
	return 0, usageErr(errors.New("expected a positive decimal destination ID"))
}

func destinationCLIError(err error) error {
	if errors.Is(err, client.ErrDestinationUnknown) {
		return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: err}
	}
	return err
}

func newDestinationsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "destinations", Short: "Manage organization backup destinations"}
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		var repeated repeatedDestinationFlag
		if errors.As(err, &repeated) {
			return usageErr(repeated)
		}
		return usageErr(err)
	})
	cmd.AddCommand(&cobra.Command{Use: "list", Short: "List backup destinations and their schedule counts", Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error {
		s, err := connect(false)
		if err != nil {
			return err
		}
		views, err := s.api.ListBackupDestinations(cmd.Context())
		if err != nil {
			return destinationCLIError(err)
		}
		if g.asJSON {
			return printJSON(views)
		}
		if len(views) == 0 {
			fmt.Fprintln(os.Stdout, "No backup destinations.")
		}
		for _, v := range views {
			printDestination(v)
		}
		return nil
	}}, &cobra.Command{Use: "show ID", Short: "Read safe metadata for one backup destination", Args: usageArgs(cobra.ExactArgs(1)), RunE: func(cmd *cobra.Command, args []string) error {
		id, err := destinationArgID(args[0])
		if err != nil {
			return err
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		v, err := s.api.GetBackupDestination(cmd.Context(), id)
		if err != nil {
			return destinationCLIError(err)
		}
		if g.asJSON {
			return printJSON(v)
		}
		printDestination(v)
		return nil
	}}, newCreateDestinationCmd(), newDeleteDestinationCmd())
	return cmd
}

func printDestination(v client.DestinationView) {
	fmt.Fprintf(os.Stdout, "%d %q endpoint=%q region=%q bucket=%q ready=%t db=%d volumes=%d buckets=%d revision=%s\n", v.ID, v.Name, v.Endpoint, v.Region, v.Bucket, v.Ready, v.Databases, v.Volumes, v.Buckets, v.Revision)
}

func newCreateDestinationCmd() *cobra.Command {
	t := client.DestinationTarget{Region: "us-east-1"}
	cmd := &cobra.Command{Use: "create", Short: "Confirm a new S3 destination and enter its key pair in a trusted terminal", Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error {
		return withProtectedInput(cmd, func(ctx context.Context, c *client.Client, read func(string) ([]byte, error)) error {
			who, err := c.Whoami(ctx)
			if err != nil {
				return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: errors.New("could not verify the organization; no destination was submitted")}
			}
			if who.Level != "operator" || who.Role != "owner" || !who.CanWrite || who.OrgID <= 0 {
				return &deployflow.Failure{Code: deployflow.ExitAuth, Err: errors.New("a live operator token owned by an organization owner is required")}
			}
			p, err := c.PreviewBackupDestination(ctx, t)
			if errors.Is(err, client.ErrDestinationUnknown) || err == nil && who.OrgID != p.OrgID {
				return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: errors.New("could not verify the destination preview; no destination was submitted")}
			}
			if err != nil {
				return destinationCLIError(err)
			}
			fmt.Fprintf(os.Stderr, "Review organization %d for context %q (%q): name=%q endpoint=%q region=%q bucket=%q\n", p.OrgID, g.contextName, c.Server(), p.Name, p.Endpoint, p.Region, p.Bucket)
			fmt.Fprintln(os.Stderr, "Input is hidden. Do not proceed in a recorded terminal or an agent session. Bucket access does not verify object permissions or restore.")
			confirm, err := read("Type confirm to continue: ")
			matched := err == nil && bytes.Equal(confirm, []byte("confirm"))
			clear(confirm)
			if !matched {
				return protectedInputRequired()
			}
			access, err := read("S3 access key: ")
			if err != nil {
				return protectedInputRequired()
			}
			defer clear(access)
			secret, err := read("S3 secret key: ")
			if err != nil {
				return protectedInputRequired()
			}
			defer clear(secret)
			if ctx.Err() != nil || len(bytes.TrimSpace(access)) == 0 || len(bytes.TrimSpace(secret)) == 0 {
				return protectedInputRequired()
			}
			out, err := c.ApplyBackupDestination(ctx, p, access, secret)
			if err != nil {
				return destinationCLIError(err)
			}
			fmt.Fprintf(os.Stdout, "Backup destination %d (created=%t).\n", out.ID, out.Created)
			return nil
		})
	}}
	bindDestinationFlag(cmd, &t.Name, "name", "destination name")
	bindDestinationFlag(cmd, &t.Endpoint, "endpoint", "explicit HTTPS endpoint, or empty for AWS")
	bindDestinationFlag(cmd, &t.Region, "region", "S3 region")
	bindDestinationFlag(cmd, &t.Bucket, "bucket", "S3 bucket")
	_ = cmd.MarkFlagRequired("name")
	_ = cmd.MarkFlagRequired("bucket")
	return cmd
}

func newDeleteDestinationCmd() *cobra.Command {
	var confirm, rev string
	cmd := &cobra.Command{Use: "delete ID", Short: "Delete an unused backup destination without deleting its S3 objects", Args: usageArgs(cobra.ExactArgs(1)), RunE: func(cmd *cobra.Command, args []string) error {
		id, err := destinationArgID(args[0])
		if err != nil {
			return err
		}
		n, err := destinationArgID(confirm)
		if err != nil {
			return err
		}
		if n != id || !destinationRevision.MatchString(rev) {
			return usageErr(errors.New("confirm the exact ID and pass its current revision"))
		}
		s, err := connect(false)
		if err != nil {
			return err
		}
		out, err := s.api.DeleteBackupDestination(cmd.Context(), id, n, rev)
		if err != nil {
			return destinationCLIError(err)
		}
		if g.asJSON {
			return printJSON(out)
		}
		fmt.Fprintf(os.Stdout, "Deleted backup destination %d. S3 objects were not deleted.\n", out.ID)
		return nil
	}}
	bindDestinationFlag(cmd, &confirm, "confirm-id", "exact decimal ID to remove")
	bindDestinationFlag(cmd, &rev, "expected-revision", "revision from destinations show")
	_ = cmd.MarkFlagRequired("confirm-id")
	_ = cmd.MarkFlagRequired("expected-revision")
	return cmd
}
