package cli

import (
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
)

func provisionCommand(use, short string, run func(*cobra.Command, *client.Client, string, string) (any, error)) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  usageArgs(cobra.ExactArgs(2)),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, arg := range args {
				if strings.TrimSpace(arg) == "" || !utf8.ValidString(arg) {
					return usageErr(errors.New("provide two nonempty UTF-8 arguments"))
				}
			}
			s, err := connect(false)
			if err != nil {
				return err
			}
			out, err := run(cmd, s.api, args[0], args[1])
			if errors.Is(err, client.ErrProvisionUnknown) {
				return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: err}
			}
			if err != nil {
				return err
			}
			return printJSON(out)
		},
	}
}

// An empty flag can silently select a server default; json.Marshal would
// replace invalid UTF-8, potentially selecting a different resource.
func provisionString(dst *string) func(string) error {
	return func(value string) error {
		if strings.TrimSpace(value) == "" || !utf8.ValidString(value) {
			return errors.New("expected a nonempty UTF-8 value")
		}
		// pflag consumes the next flag as a missing value, potentially
		// dropping --path or --tls from a public domain request.
		if strings.HasPrefix(value, "--") || value == "-c" || value == "-h" {
			return errors.New("expected a value, not another flag")
		}
		*dst = value
		return nil
	}
}

func newCreateDatabaseCmd() *cobra.Command {
	var in client.CreateDatabaseInput
	cmd := provisionCommand("create-database PROJECT/ENV NAME --db-server REF", "Create a logical database on a running PostgreSQL server (JSON, no password)",
		func(cmd *cobra.Command, api *client.Client, env, name string) (any, error) {
			if strings.TrimSpace(in.Server) == "" {
				return nil, usageErr(errors.New("--db-server is required"))
			}
			in.Name = name
			return api.CreateDatabase(cmd.Context(), env, in)
		})
	cmd.Flags().Func("db-server", "existing PostgreSQL server `name or ID`", provisionString(&in.Server))
	cmd.Flags().Func("db-name", "PostgreSQL database `name` (default derived from NAME)", provisionString(&in.DBName))
	cmd.Flags().Func("username", "PostgreSQL `role` (default database name)", provisionString(&in.Username))
	return cmd
}

func newCreateAppCmd() *cobra.Command {
	var in client.CreateAppInput
	var domain domainFlags
	var port string
	cmd := provisionCommand("create-app PROJECT/ENV NAME --image REPO --port PORT", "Create an image app without building or deploying (JSON)",
		func(cmd *cobra.Command, api *client.Client, env, name string) (any, error) {
			n, err := strconv.Atoi(port)
			if err != nil || n < 1 || n > 65535 || strings.TrimSpace(in.Image) == "" {
				return nil, usageErr(errors.New("provide --image and --port (1..65535)"))
			}
			in.Name, in.Port = name, n
			if cmd.Flags().Changed("domain") || cmd.Flags().Changed("tls") || cmd.Flags().Changed("exposed") || len(domain.Paths) != 0 {
				if strings.TrimSpace(domain.Host) == "" {
					return nil, usageErr(errors.New("provide --domain HOST for domain settings"))
				}
				if err := domain.prepare(cmd); err != nil {
					return nil, err
				}
				in.Domain = &domain.DomainInput
			}
			return api.CreateApp(cmd.Context(), env, in)
		})
	cmd.Flags().Func("image", "image `repository` without tag", provisionString(&in.Image))
	cmd.Flags().StringVar(&port, "port", "", "container port (1..65535)")
	cmd.Flags().Func("tag", "image `tag` (server default: latest)", provisionString(&in.Tag))
	cmd.Flags().Func("registry", "existing registry `name or ID`", provisionString(&in.Registry))
	cmd.Flags().Func("domain", "primary `host` (default internal NAME under the base domain)", provisionString(&domain.Host))
	domain.bind(cmd)
	return cmd
}

func newAddDomainCmd() *cobra.Command {
	var domain domainFlags
	cmd := provisionCommand("add-domain APP HOST", "Add a domain; routing can change immediately on a deployed app (JSON)",
		func(cmd *cobra.Command, api *client.Client, app, host string) (any, error) {
			domain.Host = host
			if err := domain.prepare(cmd); err != nil {
				return nil, err
			}
			return api.AddDomain(cmd.Context(), app, domain.DomainInput)
		})
	domain.bind(cmd)
	return cmd
}

type domainFlags struct {
	client.DomainInput
	tls bool
}

func (d *domainFlags) bind(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&d.tls, "tls", false, "request HTTPS; omit to inherit shared host TLS, --tls=false requests HTTP")
	cmd.Flags().BoolVar(&d.Exposed, "exposed", false, "expose publicly (confirm public access and HTTPS first)")
	cmd.Flags().StringArrayVar(&d.Paths, "path", nil, "path prefix (repeat for more; default all paths)")
}

func (d *domainFlags) prepare(cmd *cobra.Command) error {
	if cmd.Flags().Changed("tls") {
		d.TLS = &d.tls
	}
	for _, path := range d.Paths {
		if !strings.HasPrefix(path, "/") || strings.TrimSpace(path) != path || !utf8.ValidString(path) || strings.ContainsAny(path, "\r\n") {
			return usageErr(errors.New("provide one prefix starting with / per --path"))
		}
		if strings.Trim(path, "/") == "" && (path != "/" || len(d.Paths) != 1) {
			return usageErr(errors.New("use --path / alone for all paths, or specify only restricted prefixes"))
		}
	}
	return nil
}

func newLinkDatabaseCmd() *cobra.Command {
	var in client.LinkDatabaseInput
	cmd := provisionCommand("link-database APP VAR (--database NAME | --db-server REF)", "Link a database field for the next deploy (JSON, no value)",
		func(cmd *cobra.Command, api *client.Client, app, variable string) (any, error) {
			if (in.Database == "") == (in.Server == "") {
				return nil, usageErr(errors.New("provide exactly one of --database or --db-server"))
			}
			in.Var = variable
			return api.LinkDatabase(cmd.Context(), app, in)
		})
	cmd.Flags().Func("database", "logical PostgreSQL database `name` in the app's environment", provisionString(&in.Database))
	cmd.Flags().Func("db-server", "non-PostgreSQL server `name or ID` in the organization", provisionString(&in.Server))
	cmd.Flags().Func("field", "connection `field` (default url; required for S3)", provisionString(&in.Field))
	cmd.Flags().Func("scheme", "PostgreSQL URL `scheme`: postgres or postgresql", provisionString(&in.Scheme))
	return cmd
}
