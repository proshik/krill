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
	ErrIngressOperator  = errors.New("ingress operator rights unavailable")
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
		if err := checkIngressClaims(ctx, q, want); err != nil {
			return err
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

// Take the settings row after the host locks, as ReserveLinkHost does.
func checkIngressClaims(ctx context.Context, q *db.Queries, want []string) error {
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
	return nil
}

func (s *Store) ChangeIngressHost(ctx context.Context, host, peer string, expected int64, reserve bool, authorize func(context.Context, db.DBTX) bool) (bool, error) {
	host, err := panel.NormalizeHost(host)
	if err != nil {
		return false, err
	}
	var changed bool
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockKeys(ctx, tx, []string{ingressListLock, hostLockKey(host)}); err != nil {
			return err
		}
		var want []string
		if reserve {
			want = []string{host}
		}
		if err := checkIngressClaims(ctx, q, want); err != nil {
			return err
		}
		peers, err := q.LockLinkIngressPeers(ctx, []string{peer})
		if err != nil {
			return err
		}
		if len(peers) != 1 || peers[0].ID != expected {
			return ErrIngressPeer
		}
		var owner int64
		err = tx.QueryRow(ctx, `SELECT peer_id FROM link_ingress_hosts WHERE host=$1 FOR UPDATE`, host).Scan(&owner)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if !authorize(ctx, tx) {
			return ErrIngressOperator
		}
		if err == nil && owner != expected {
			return &ConflictError{Key: KeyReservedLink}
		}
		if reserve == (err == nil) {
			return nil
		}
		stmt := `DELETE FROM link_ingress_hosts WHERE host=$1 AND peer_id=$2`
		if reserve {
			stmt = `INSERT INTO link_ingress_hosts(host,peer_id) VALUES ($1,$2)`
		}
		tag, err := tx.Exec(ctx, stmt, host, expected)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrIngressPeer
		}
		changed = true
		return nil
	})
	return changed && err == nil, err
}

// Unlike a general host selection, installed ingress may never extend to a new sibling claim.
func (s *Store) SetFixedIngress(ctx context.Context, host string, domainID, appID, orgID int64, enabled bool) error {
	return s.inHostTx(ctx, host, func(q *db.Queries) error {
		if enabled {
			settings, err := q.LockLinkSettings(ctx)
			if err != nil {
				return err
			}
			app, err := q.GetLinkEgressAppPath(ctx, appID)
			if err != nil {
				return err
			}
			granted, err := q.LinkOrgGranted(ctx, orgID)
			if err != nil {
				return err
			}
			if !settings.PairedAt.Valid || app.OrgID != orgID || !granted {
				return ErrViaRelayUnavailable
			}
		}
		claims, err := q.ListDomainClaimsByHost(ctx, host)
		if err != nil {
			return err
		}
		if len(claims) != 1 || claims[0].ID != domainID || claims[0].ApplicationID != appID {
			return ErrViaRelayUnavailable
		}
		if enabled {
			d, err := q.GetDomain(ctx, domainID)
			if err != nil {
				return err
			}
			if !d.Tls || !d.Exposed || d.RedirectToPrimary || d.Paths != "" || d.AllowedIps != "" || d.BasicAuthUsers != "" || d.ViaRelay {
				return ErrViaRelayUnavailable
			}
			if err := reservedErr(ctx, q, host); err != nil {
				return err
			}
		}
		return q.SetDomainViaRelayByHost(ctx, db.SetDomainViaRelayByHostParams{Host: host, ViaRelay: enabled})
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
