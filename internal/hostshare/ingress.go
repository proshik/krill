package hostshare

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/panel"
)

var (
	ErrIngressRelayOnly = errors.New("ingress reservations require the relay role")
	ErrIngressDuplicate = errors.New("duplicate ingress host")
	ErrIngressPeer      = errors.New("unknown ingress peer")
	ErrIngressAllowlist = errors.New("invalid ingress allowlist entry")
)

// IngressHost is a relay reservation for a named, already paired peer.
// An empty AllowedIPs list permits any IP; otherwise each entry is an IP or CIDR.
type IngressHost struct {
	Host       string
	Peer       string
	AllowedIPs []string
}

const ingressListLock = "krill.link-ingress-hosts"

// ReplaceIngressHosts replaces the relay's complete list atomically. The list
// lock serializes replacements; the sorted host locks cover the union of old
// and new claims, so the panel, link host and domains see one winner per host.
func (s *Store) ReplaceIngressHosts(ctx context.Context, hosts []IngressHost) error {
	want := make([]string, 0, len(hosts))
	names := make([]string, 0, len(hosts))
	normalized := make(map[string]IngressHost, len(hosts))
	for _, h := range hosts {
		var err error
		h.Host, err = panel.NormalizeHost(h.Host)
		if err != nil {
			return err
		}
		if _, ok := normalized[h.Host]; ok {
			return ErrIngressDuplicate
		}
		h.AllowedIPs, err = ingressCIDRs(h.AllowedIPs)
		if err != nil {
			return err
		}
		normalized[h.Host] = h
		want = append(want, h.Host)
		names = append(names, h.Peer)
	}
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockKeys(ctx, tx, []string{ingressListLock}); err != nil {
			return err
		}
		old, err := q.ListLinkIngressHosts(ctx)
		if err != nil {
			return err
		}
		keys := make([]string, 0, len(old)+len(want))
		for _, list := range [][]string{old, want} {
			for _, host := range list {
				keys = append(keys, hostLockKey(host))
			}
		}
		slices.Sort(keys)
		if err := lockKeys(ctx, tx, slices.Compact(keys)); err != nil {
			return err
		}
		// ReserveLinkHost takes its host lock before the settings row too.
		settings, err := q.LockLinkSettings(ctx)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if settings.Role != "relay" {
			return ErrIngressRelayOnly
		}
		panelRow, err := q.GetPanelGateway(ctx)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		for _, host := range want {
			switch {
			case settings.LinkHost != nil && strings.EqualFold(*settings.LinkHost, host):
				return &ConflictError{Key: KeyReservedLink}
			case panelRow.State != "off" && strings.EqualFold(panelRow.Host, host):
				return &ConflictError{Key: KeyReservedPanel}
			}
			n, err := q.CountLinkHostDomains(ctx, host)
			if err != nil {
				return err
			}
			if n > 0 {
				return &ConflictError{Key: KeyHostTaken}
			}
		}
		peers, err := q.LockLinkIngressPeers(ctx, names)
		if err != nil {
			return err
		}
		ids := make(map[string]int64, len(peers))
		for _, p := range peers {
			ids[p.Name] = p.ID
		}
		for _, host := range want {
			h := normalized[host]
			peerID, ok := ids[h.Peer]
			if !ok {
				return ErrIngressPeer
			}
			if err := q.UpsertLinkIngressHost(ctx, db.UpsertLinkIngressHostParams{
				Host: host, PeerID: peerID, AllowedIps: strings.Join(h.AllowedIPs, "\n"),
			}); err != nil {
				return fmt.Errorf("save ingress host: %w", err)
			}
		}
		return q.DeleteLinkIngressHostsExcept(ctx, want)
	})
}

func ingressCIDRs(entries []string) ([]string, error) {
	normalized := make([]string, 0, len(entries))
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		s := strings.TrimSpace(entry)
		var cidr string
		if _, network, err := net.ParseCIDR(s); err == nil {
			cidr = network.String()
		} else if ip := net.ParseIP(s); ip != nil {
			if ip.To4() != nil {
				cidr = ip.String() + "/32"
			} else {
				cidr = ip.String() + "/128"
			}
		} else {
			return nil, ErrIngressAllowlist
		}
		if !seen[cidr] {
			normalized = append(normalized, cidr)
			seen[cidr] = true
		}
	}
	return normalized, nil
}
