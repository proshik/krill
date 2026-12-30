package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/proshik/krill/internal/krillcli/cliconfig"
	"github.com/proshik/krill/internal/krillcli/client"
	"github.com/proshik/krill/internal/krillcli/deployflow"
	"github.com/proshik/krill/internal/panel"
	"github.com/spf13/cobra"
)

func linkPairCommand() *cobra.Command {
	var relayName, clientName, name string
	cmd := &cobra.Command{
		Use:   "pair",
		Short: "Pair once using two named HTTPS contexts in a trusted local terminal",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 {
				return usageErr(errors.New("Link pairing takes no positional arguments or code"))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("json") {
				return usageErr(errors.New("Link pairing does not support --json"))
			}
			if strings.TrimSpace(relayName) == "" || strings.TrimSpace(clientName) == "" || relayName == clientName || cmd.Flags().Changed("context") {
				return usageErr(errors.New("Link pairing requires two distinct named contexts (--relay-context and --client-context)"))
			}
			if !linkPeerName.MatchString(name) {
				return usageErr(errors.New("invalid or missing --peer-name"))
			}
			tty, err := openLinkTerminal()
			if err != nil {
				return usageErr(err)
			}
			defer tty.Close()
			if err := linkContextOverrides(cmd); err != nil {
				return err
			}
			if insecure, _, err := cliconfig.InsecurePermissions(); err != nil || insecure {
				return usageErr(errors.New("Link pairing requires a readable private named-context store"))
			}
			store, err := cliconfig.Load()
			if err != nil {
				return usageErr(errors.New("could not load the Link context store"))
			}
			rc, err := linkNamedContext(store, relayName)
			if err != nil {
				return usageErr(errors.New("the named relay context is missing or incomplete"))
			}
			cc, err := linkNamedContext(store, clientName)
			if err != nil {
				return usageErr(errors.New("the named client context is missing or incomplete"))
			}
			relay, err := client.NewLinkPairClient(rc.Server, rc.Token, userAgent())
			if err != nil {
				return usageErr(fmt.Errorf("relay context: %w", err))
			}
			peer, err := client.NewLinkPairClient(cc.Server, cc.Token, userAgent())
			if err != nil {
				return usageErr(fmt.Errorf("client context: %w", err))
			}
			if relay.Origin() == peer.Origin() || strings.TrimSpace(rc.Token) == strings.TrimSpace(cc.Token) {
				return usageErr(errors.New("Link pairing requires two distinct HTTPS origins and credentials"))
			}
			ctx := cmd.Context()
			before, err := readLinkPair(ctx, relay, peer, name, time.Time{})
			if err != nil {
				var refusal *client.APIError
				if errors.As(err, &refusal) && refusal.IsConflict() {
					return fmt.Errorf("%w. No invitation issued. %s", err, observeLinkPair(ctx, relay, peer, name))
				}
				return err
			}
			prompt := fmt.Sprintf("Relay %q at %q (user %d, org %d, org role %s)\nClient %q at %q (user %d, org %d, org role %s)\n"+
				"Pair peer %q via %s (relay CA %s).\n"+
				"Confirm both installations, reachability of this Link address from the client's network, and that neither endpoint nor its TLS terminators record bodies.\n"+
				"Use a trusted local terminal and an interval with no concurrent changes. Status alone does not test the route.",
				relayName, relay.Origin(), before.relay.user, before.relay.org, before.relay.role,
				clientName, peer.Origin(), before.peer.user, before.peer.org, before.peer.role,
				name, net.JoinHostPort(before.host, "443"), before.ca)
			if err := confirmLink(ctx, tty, prompt); err != nil {
				return err
			}
			verify := func(ctx context.Context, expiry time.Time) error {
				current, err := readLinkPair(ctx, relay, peer, name, expiry)
				if err == nil && current != before {
					return errors.New("Link address, identity or state changed after confirmation")
				}
				return err
			}
			if err := verify(ctx, time.Time{}); err != nil {
				return fmt.Errorf("no invitation issued: %w", err)
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			err = relay.PairWith(ctx, peer, name, before.host, before.ca, verify)
			if err != nil {
				observation := observeLinkPair(ctx, relay, peer, name)
				if errors.Is(err, client.ErrLinkOutcomeUnknown) {
					return &deployflow.Failure{Code: deployflow.ExitTimeout, Err: fmt.Errorf("%w. No retry or cleanup; recheck both installations before acting. %s", err, observation)}
				}
				return fmt.Errorf("%w. No retry or cleanup; recheck both installations before acting. %s", err, observation)
			}
			fmt.Fprintln(tty, "Pairing accepted. Use Link status on both installations to check the session.")
			return nil
		},
	}
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, _ error) error { return usageErr(errors.New("invalid Link pairing option")) })
	cmd.Flags().StringVar(&relayName, "relay-context", "", "Saved HTTPS relay context")
	cmd.Flags().StringVar(&clientName, "client-context", "", "Saved HTTPS client context")
	cmd.Flags().StringVar(&name, "peer-name", "", "Name of the new peer on the relay")
	return cmd
}

type linkPairSide struct {
	user, org          int64
	role, url, version string
	gateway, listener  string
}

type linkPairSnapshot struct {
	relay, peer    linkPairSide
	host, ca, cert string
}

func readLinkPair(ctx context.Context, relay, peer *client.LinkPairClient, name string, expiry time.Time) (linkPairSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r, rs, err := readLinkPairSide(ctx, relay)
	if err != nil {
		return linkPairSnapshot{}, fmt.Errorf("relay preflight: %w", err)
	}
	c, cs, err := readLinkPairSide(ctx, peer)
	if err != nil {
		return linkPairSnapshot{}, fmt.Errorf("client preflight: %w", err)
	}
	if r.gateway == c.gateway || r.listener == c.listener || (r.url != "" && r.url == c.url) {
		return linkPairSnapshot{}, errors.New("the two Link installation identities are not distinct")
	}
	ca, cert := rs.Certificates["ca"], rs.Certificates["server"]
	host, hostErr := panel.NormalizeHost(rs.LinkHost)
	if rs.Role != "relay" || hostErr != nil || host != rs.LinkHost || !validLinkCertificate(ca) || !validLinkCertificate(cert) {
		return linkPairSnapshot{}, errors.New("relay host or certificate could not be verified")
	}
	if cs.Role != "client" || cs.Client == nil || cs.Client.State != "unpaired" || cs.Client.RelaySNI != "" || cs.Client.RelayCASHA256 != "" || cs.Certificates["client"] != (client.LinkCertificate{}) {
		return linkPairSnapshot{}, &client.APIError{HTTPStatus: 409, Code: "conflict", Message: "client is not verifiably unpaired; inspect the saved pair and relay state"}
	}
	for _, p := range rs.Peers {
		if p.Name == name {
			return linkPairSnapshot{}, &client.APIError{HTTPStatus: 409, Code: "conflict", Message: "peer name already exists on the relay"}
		}
	}
	var invitations int
	for _, open := range rs.OpenCodes {
		if open.PeerName == name {
			invitations++
			if expiry.IsZero() || !open.ExpiresAt.Equal(expiry) {
				return linkPairSnapshot{}, &client.APIError{HTTPStatus: 409, Code: "conflict", Message: "another open invitation exists for this peer; inspect both installations"}
			}
		}
	}
	if !expiry.IsZero() && invitations != 1 {
		return linkPairSnapshot{}, errors.New("the issued invitation is not confirmed open on the relay")
	}
	return linkPairSnapshot{relay: r, peer: c, host: host, ca: ca.SHA256, cert: cert.SHA256}, nil
}

func readLinkPairSide(ctx context.Context, endpoint *client.LinkPairClient) (linkPairSide, client.LinkStatus, error) {
	who, err := endpoint.Identity(ctx)
	if err != nil {
		return linkPairSide{}, client.LinkStatus{}, err
	}
	s, err := endpoint.Status(ctx) // The server checks live instance and org privileges, not can_write.
	if err != nil {
		return linkPairSide{}, s, err
	}
	g, l := s.Certificates["gateway"], s.Certificates["listener"]
	if len(s.Errors) != 0 || who.Level != "operator" || (who.Role != "admin" && who.Role != "owner") ||
		who.UserID <= 0 || who.OrgID <= 0 || who.Instance == nil || who.Instance.Version == "" || !validLinkCertificate(g) || !validLinkCertificate(l) {
		return linkPairSide{}, s, errors.New("could not verify live operator identity and Link readiness")
	}
	var reported string
	if who.Instance.URL != "" {
		u, err := url.Parse(who.Instance.URL)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return linkPairSide{}, s, errors.New("could not verify the answering installation metadata")
		}
		reported = strings.ToLower(u.Hostname())
		if p := u.Port(); p != "" && p != "443" && p != "80" {
			reported = net.JoinHostPort(reported, p)
		}
	}
	return linkPairSide{user: who.UserID, org: who.OrgID, role: who.Role, url: reported, version: who.Instance.Version, gateway: g.SHA256, listener: l.SHA256}, s, nil
}

func validLinkFingerprint(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validLinkCertificate(c client.LinkCertificate) bool {
	return validLinkFingerprint(c.SHA256) && c.NotAfter.After(time.Now())
}

func observeLinkPair(ctx context.Context, relay, peer *client.LinkPairClient, name string) string {
	read := func(c *client.LinkPairClient) (client.LinkStatus, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		defer cancel()
		return c.Status(ctx)
	}
	rs, rerr := read(relay)
	cs, cerr := read(peer)
	var report strings.Builder
	report.WriteString("Relay: ")
	if rerr != nil || rs.Role != "relay" {
		report.WriteString("status unavailable or role changed")
	} else {
		var found bool
		for _, p := range rs.Peers {
			if p.Name == name {
				found = true
				fmt.Fprintf(&report, "peer visible (connected %t", p.Connected)
				if validLinkFingerprint(p.Certificate.SHA256) {
					fmt.Fprintf(&report, ", certificate %s", p.Certificate.SHA256)
				}
				report.WriteByte(')')
				break
			}
		}
		if !found {
			report.WriteString("peer not visible")
		}
		for _, open := range rs.OpenCodes {
			if open.PeerName == name {
				fmt.Fprintf(&report, "; open invitation expires at %s", open.ExpiresAt.UTC().Format(time.RFC3339))
			}
		}
	}
	report.WriteString(". Client: ")
	if cerr != nil || cs.Role != "client" || cs.Client == nil {
		report.WriteString("status unavailable or role changed")
	} else if cs.Client.State == "unpaired" && cs.Client.RelaySNI == "" && cs.Client.RelayCASHA256 == "" && cs.Certificates["client"].SHA256 == "" {
		report.WriteString("no visible saved pair")
	} else {
		fmt.Fprintf(&report, "not visibly unpaired (connected %t)", cs.Client.State == "connected")
		if host, err := panel.NormalizeHost(cs.Client.RelaySNI); err == nil && host == cs.Client.RelaySNI {
			fmt.Fprintf(&report, "; relay SNI %s", host)
		}
		if v := cs.Client.RelayCASHA256; validLinkFingerprint(v) {
			fmt.Fprintf(&report, "; relay CA %s", v)
		}
		if v := cs.Certificates["client"].SHA256; validLinkFingerprint(v) {
			fmt.Fprintf(&report, "; client certificate %s", v)
		}
	}
	return report.String() + ". Observations do not prove which request took effect."
}
