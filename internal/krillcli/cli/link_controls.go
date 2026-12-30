package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/proshik/krill/internal/krillcli/cliconfig"
	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/proshik/krill/internal/panel"
	"github.com/spf13/cobra"
)

var linkPeerName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

func linkContextOverrides(cmd *cobra.Command) error {
	if cmd.Flags().Changed("server") || os.Getenv(cliconfig.EnvServer) != "" ||
		os.Getenv(cliconfig.EnvToken) != "" || os.Getenv(cliconfig.EnvContext) != "" {
		return usageErr(errors.New("Link controls do not accept server, token or context overrides; use saved named contexts"))
	}
	return nil
}

func linkNamedContext(store *cliconfig.Store, name string) (cliconfig.Context, error) {
	c, exists := store.Contexts[name]
	if !exists || strings.TrimSpace(c.Server) == "" || strings.TrimSpace(c.Token) == "" {
		return cliconfig.Context{}, usageErr(fmt.Errorf("named Link context %q is missing or incomplete", name))
	}
	return c, nil
}

func connectLink(cmd *cobra.Command) (*client.Client, error) {
	if !cmd.Flags().Changed("context") || strings.TrimSpace(g.contextName) == "" {
		return nil, usageErr(errors.New("an explicit named --context is required for Link controls"))
	}
	if err := linkContextOverrides(cmd); err != nil {
		return nil, err
	}
	store, err := cliconfig.Load()
	if err != nil {
		return nil, usageErr(err)
	}
	c, err := linkNamedContext(store, g.contextName)
	if err != nil {
		return nil, err
	}
	return client.New(c.Server, c.Token, userAgent())
}

type linkChange struct {
	preview func(context.Context, *client.Client) (string, error)
	apply   func(context.Context, *client.Client) (any, error)
}

func (change linkChange) run(cmd *cobra.Command) error {
	tty, err := openLinkTerminal()
	if err != nil {
		return usageErr(err)
	}
	defer tty.Close()
	c, err := connectLink(cmd)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	before, err := change.preview(ctx, c)
	if err != nil {
		return err
	}
	prompt := fmt.Sprintf("Link context %q at %q\n%s\nConfirm there are no concurrent changes in this window.", g.contextName, c.Server(), before)
	if err := confirmLink(ctx, tty, prompt); err != nil {
		return err
	}
	current, err := change.preview(ctx, c)
	if err != nil {
		return err
	}
	if current != before {
		return fmt.Errorf("Link state changed; no write sent. Review the current state and confirm again:\n%s", current)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	result, err := change.apply(ctx, c)
	if err == nil {
		return printJSON(result)
	}
	var apiErr *client.APIError
	if errors.As(err, &apiErr) && apiErr.HTTPStatus >= 400 && apiErr.HTTPStatus < 500 && !apiErr.IsConflict() {
		return err
	}
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	current, readErr := change.preview(check, c)
	if readErr != nil {
		current = "unavailable; re-read this target before deciding what to do"
	}
	if apiErr != nil && apiErr.IsConflict() {
		// A role change can have been saved before the server reports unready.
		return fmt.Errorf("%w; not repeated. Current preview:\n%s", err, current)
	}
	return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: fmt.Errorf("%w: no retry. Current preview (not proof of the write's outcome):\n%s", client.ErrLinkOutcomeUnknown, current)}
}

func addLinkControls(root *cobra.Command) {
	root.AddCommand(&cobra.Command{Use: "status", Short: "Read stock Link role, peers and policy", Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := connectLink(cmd)
		if err != nil {
			return err
		}
		status, err := c.LinkStatus(cmd.Context())
		if err != nil {
			return err
		}
		return printJSON(status)
	}}, linkSetRoleCommand(), linkRemovePeerCommand(), linkUnpairCommand(), linkDestinationsCommand(false), linkOrgGrantsCommand(), linkPairCommand())
	app := &cobra.Command{Use: "app", Short: "Read or save one application's Link egress"}
	app.AddCommand(&cobra.Command{Use: "status APP", Short: "Read saved and offered egress and pending status", Args: usageArgs(cobra.ExactArgs(1)), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := connectLink(cmd)
		if err != nil {
			return err
		}
		state, err := c.AppLink(cmd.Context(), args[0])
		if err != nil {
			return err
		}
		return printJSON(state)
	}}, linkDestinationsCommand(true))
	root.AddCommand(app)
}

func linkSetRoleCommand() *cobra.Command {
	var host string
	cmd := &cobra.Command{Use: "set-role off|client|relay", Short: "Change the Link role and relay hostname", Args: usageArgs(cobra.ExactArgs(1)), RunE: func(cmd *cobra.Command, args []string) error {
		role := args[0]
		switch role {
		case "relay":
			normalized, err := panel.NormalizeHost(host)
			if err != nil {
				return usageErr(errors.New("relay requires a valid --link-host"))
			}
			host = normalized
		case "off", "client":
			if cmd.Flags().Changed("link-host") {
				return usageErr(errors.New("--link-host is only valid for a relay"))
			}
		default:
			return usageErr(errors.New("role must be off, client or relay"))
		}
		return (linkChange{
			preview: func(ctx context.Context, c *client.Client) (string, error) {
				s, err := c.LinkStatus(ctx)
				return fmt.Sprintf("Role %q (host %q) -> %q (host %q). Active Link connections can be interrupted.", s.Role, s.LinkHost, role, host), err
			},
			apply: func(ctx context.Context, c *client.Client) (any, error) {
				return linkOK(), c.SetLinkRole(ctx, role, host)
			},
		}).run(cmd)
	}}
	cmd.Flags().StringVar(&host, "link-host", "", "Public hostname for a relay")
	return cmd
}

func linkRemovePeerCommand() *cobra.Command {
	return &cobra.Command{Use: "remove-peer NAME", Short: "Revoke a relay peer and drop its session", Args: usageArgs(cobra.ExactArgs(1)), RunE: func(cmd *cobra.Command, args []string) error {
		name := args[0]
		if !linkPeerName.MatchString(name) {
			return usageErr(errors.New("invalid Link peer name"))
		}
		var present bool
		return (linkChange{
			preview: linkRolePreview("relay", func(s client.LinkStatus) string {
				present = false
				for _, p := range s.Peers {
					if p.Name == name {
						present = true
						return fmt.Sprintf("Remove peer %q (certificate %q) and disconnect it. The client's saved pair remains.", name, p.Certificate.SHA256)
					}
				}
				return fmt.Sprintf("Peer %q is absent; no removal is needed.", name)
			}),
			apply: func(ctx context.Context, c *client.Client) (any, error) {
				if !present {
					return linkOK(), nil
				}
				return linkOK(), c.RemoveLinkPeer(ctx, name)
			},
		}).run(cmd)
	}}
}

func linkUnpairCommand() *cobra.Command {
	return &cobra.Command{Use: "unpair", Short: "Forget the client's relay without removing its peer", Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error {
		return (linkChange{
			preview: linkRolePreview("client", func(s client.LinkStatus) string {
				relay, ca := "", ""
				if s.Client != nil {
					relay, ca = s.Client.RelaySNI, s.Client.RelayCASHA256
				}
				return fmt.Sprintf("Forget the local pair (relay %q, CA %q, client certificate %q). The peer remains on the relay.", relay, ca, s.Certificates["client"].SHA256)
			}),
			apply: func(ctx context.Context, c *client.Client) (any, error) { return linkOK(), c.UnpairLink(ctx) },
		}).run(cmd)
	}}
}

func linkRolePreview(role string, describe func(client.LinkStatus) string) func(context.Context, *client.Client) (string, error) {
	return func(ctx context.Context, c *client.Client) (string, error) {
		s, err := c.LinkStatus(ctx)
		if err != nil {
			return "", err
		}
		if s.Role != role {
			return "", &client.APIError{HTTPStatus: 409, Code: "conflict", Message: "Link is not a " + role}
		}
		return describe(s), nil
	}
}

func linkOK() map[string]string { return map[string]string{"status": "ok"} }

func linkDestinationsCommand(app bool) *cobra.Command {
	var inputs []string
	var clear bool
	cmd := &cobra.Command{Use: "set-destinations", Short: "Replace the complete relay destination allowlist", Args: usageArgs(cobra.NoArgs)}
	if app {
		cmd.Use, cmd.Short, cmd.Args = "set-egress APP", "Save complete app egress without deploying", usageArgs(cobra.ExactArgs(1))
	}
	cmd.Flags().StringArrayVar(&inputs, "destination", nil, "TLS host:port; repeat for each entry in the complete set")
	cmd.Flags().BoolVar(&clear, "clear", false, "Explicitly clear the entire set")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := linkListInput(clear, len(inputs)); err != nil {
			return err
		}
		if app && len(inputs) > 50 {
			return usageErr(errors.New("app egress accepts at most 50 destination inputs"))
		}
		want := make([]string, 0, len(inputs))
		for _, value := range inputs {
			h, p, err := net.SplitHostPort(strings.TrimSpace(value))
			if err != nil {
				return usageErr(errors.New("expected TLS host:port"))
			}
			host, hostErr := panel.NormalizeHost(h)
			port, portErr := strconv.Atoi(strings.TrimSpace(p))
			if hostErr != nil || portErr != nil || port < 1 || port > 65535 {
				return usageErr(errors.New("expected a valid TLS hostname and port 1..65535"))
			}
			want = append(want, net.JoinHostPort(host, strconv.Itoa(port)))
		}
		slices.Sort(want)
		want = slices.Compact(want)
		if len(want) > 50 {
			return usageErr(errors.New("relay accepts at most 50 distinct destinations"))
		}
		if app {
			return linkAppEgressChange(args[0], want).run(cmd)
		}
		return (linkChange{
			preview: linkRolePreview("relay", func(s client.LinkStatus) string {
				return fmt.Sprintf("Relay %q: affects new connections for all peers; existing streams need not close.\n%s", s.LinkHost, linkListDiff(s.Destinations, want, "%q"))
			}),
			apply: func(ctx context.Context, c *client.Client) (any, error) {
				return linkOK(), c.SetLinkDestinations(ctx, want)
			},
		}).run(cmd)
	}
	return cmd
}

func linkOrgGrantsCommand() *cobra.Command {
	var inputs []string
	var clear bool
	cmd := &cobra.Command{Use: "set-org-grants", Short: "Replace all client Link organization grants", Args: usageArgs(cobra.NoArgs), RunE: func(cmd *cobra.Command, _ []string) error {
		if err := linkListInput(clear, len(inputs)); err != nil {
			return err
		}
		want := make([]int64, 0, len(inputs))
		for _, value := range inputs {
			id, err := strconv.ParseInt(value, 10, 64)
			if err != nil || id <= 0 {
				return usageErr(errors.New("org grants must be positive 64-bit integer IDs"))
			}
			want = append(want, id)
		}
		slices.Sort(want)
		want = slices.Compact(want)
		return (linkChange{
			preview: linkRolePreview("client", func(s client.LinkStatus) string {
				return "Revocation affects new connections for the organization. Additions require the server rollback gate.\n" + linkListDiff(s.OrgGrants, want, "%v")
			}),
			apply: func(ctx context.Context, c *client.Client) (any, error) {
				return linkOK(), c.SetLinkOrgGrants(ctx, want)
			},
		}).run(cmd)
	}}
	cmd.Flags().StringArrayVar(&inputs, "org", nil, "Organization ID; repeat for each entry in the complete set")
	cmd.Flags().BoolVar(&clear, "clear", false, "Explicitly clear all grants")
	return cmd
}

func linkAppEgressChange(ref string, want []string) linkChange {
	var appID string
	return linkChange{
		preview: func(ctx context.Context, c *client.Client) (string, error) {
			who, err := c.LinkIdentity(ctx)
			if err != nil {
				return "", err
			}
			if !who.CanWrite || (who.Role != "admin" && who.Role != "owner") {
				return "", &client.APIError{HTTPStatus: 403, Code: "forbidden", Message: "application egress requires live organization write permission"}
			}
			a, err := c.LookupLinkApp(ctx, ref)
			if err != nil {
				return "", err
			}
			appID = strconv.FormatInt(a.ID, 10)
			s, err := c.AppLink(ctx, appID)
			return fmt.Sprintf("App %q (id %s, org %d, user %d).\nOffered: %q; pending: %t.\nSaving may immediately affect new connections of an attached app. Existing streams may remain. No deploy will be queued. The server checks rollback compatibility.\n%s", a.Path, appID, who.OrgID, who.UserID, s.Offered, s.Pending, linkListDiff(s.Saved, want, "%q")), err
		},
		apply: func(ctx context.Context, c *client.Client) (any, error) { return c.SetAppEgress(ctx, appID, want) },
	}
}

func linkListInput(clear bool, n int) error {
	if clear == (n > 0) {
		return usageErr(errors.New("provide the complete set or --clear, not both and not neither"))
	}
	return nil
}

func linkListDiff[T comparable](before, after []T, format string) string {
	var removed, added []T
	for _, v := range before {
		if !slices.Contains(after, v) {
			removed = append(removed, v)
		}
	}
	for _, v := range after {
		if !slices.Contains(before, v) {
			added = append(added, v)
		}
	}
	return fmt.Sprintf("Current: "+format+"\nComplete replacement: "+format+"\nAdd: "+format+"\nRemove: "+format, before, after, added, removed)
}
