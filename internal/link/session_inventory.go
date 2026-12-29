package link

import (
	"context"
	"crypto/rand"
	"errors"
	"regexp"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/panel"
)

// Each ping loop retains its own cell, even when a replacement is already live.
type sessionMetrics struct {
	id  string
	rtt atomic.Pointer[time.Duration]
}

func newSessionMetrics() *sessionMetrics { return &sessionMetrics{id: rand.Text()} }

func (m *sessionMetrics) latency() time.Duration {
	if m != nil {
		if rtt := m.rtt.Load(); rtt != nil {
			return *rtt
		}
	}
	return 0
}

// Hello strings are peer input, not authenticated build metadata.
var linkBuildVersion = regexp.MustCompile(`^(dev(\+[0-9a-f]{7,40}(-dirty)?)?|v[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}(-(test|rc[0-9]{1,5}|[0-9]{1,9}-g[0-9a-f]{7,40})(-dirty)?)?)$`)

func safeLinkVersion(v string) string {
	if linkBuildVersion.MatchString(v) {
		return v
	}
	return ""
}

type SessionMetadata struct {
	ID            string         `json:"session_id"`
	Since         time.Time      `json:"since"`
	RemoteVersion string         `json:"remote_version,omitempty"`
	LatencyNS     *time.Duration `json:"latency_ns,omitempty"`
	Egress        bool           `json:"egress"`
}

func (m *sessionMetrics) snapshot(since time.Time, version string, egress bool) *SessionMetadata {
	out := &SessionMetadata{ID: m.id, Since: since.UTC(), RemoteVersion: safeLinkVersion(version), Egress: egress}
	if sample := m.rtt.Load(); sample != nil {
		out.LatencyNS = new(*sample)
	}
	return out
}

type InventoryDestination struct {
	Destination string `json:"destination"`
	Allowed     *bool  `json:"allowed"`
}

type InventoryService struct {
	ServiceID    int64                  `json:"service_id"`
	Destinations []InventoryDestination `json:"destinations"`
}

type ClientInventory struct {
	State           string             `json:"state"`
	Session         *SessionMetadata   `json:"session,omitempty"`
	Offered         []string           `json:"offered"`
	OrgGrants       []int64            `json:"org_grants"`
	GrantCandidates []int64            `json:"grant_candidates"`
	Services        []InventoryService `json:"services"`
}

type PeerInventory struct {
	PeerID   int64              `json:"peer_id"`
	Name     string             `json:"name"`
	State    string             `json:"state"`
	Session  *SessionMetadata   `json:"session,omitempty"`
	Services []InventoryService `json:"services"`
}

type RelayInventory struct {
	Offered []string        `json:"offered"`
	Peers   []PeerInventory `json:"peers"`
}

type SessionInventory struct {
	Role         string                `json:"role"`
	Client       *ClientInventory      `json:"client,omitempty"`
	Relay        *RelayInventory       `json:"relay,omitempty"`
	Requirements InventoryRequirements `json:"requirements"`
}

type InventoryRequirements struct {
	Client                  string `json:"client"`
	Relay                   string `json:"relay"`
	Egress                  string `json:"egress,omitempty"`
	Rollback                string `json:"rollback,omitempty"`
	ListenerFailed          bool   `json:"listener_failed,omitempty"`
	RelayCertificatesFailed bool   `json:"relay_certificates_failed,omitempty"`
}

func inventoryRequirement(err error) string {
	switch {
	case err == nil:
		return "met"
	case errors.Is(err, panel.ErrAdvertiseUnset):
		return "advertise_unset"
	case errors.Is(err, panel.ErrListenLoopback):
		return "ui_loopback"
	case errors.Is(err, ErrLinkListenLoopback):
		return "link_loopback"
	case errors.Is(err, ErrLinkPortTaken):
		return "port_taken"
	default:
		return "invalid_listener"
	}
}

var ErrInventoryBusy = errors.New("link settings busy")

// SessionInventory keeps operator edits out of the read and uses one database
// snapshot for policy and grants. A reconnect can still happen independently.
func (s *Service) SessionInventory(ctx context.Context, orgID, userID int64) (SessionInventory, error) {
	if !s.opMu.TryRLock() {
		return SessionInventory{}, ErrInventoryBusy
	}
	defer s.opMu.RUnlock()
	if !s.mu.TryLock() {
		return SessionInventory{}, ErrInventoryBusy
	}
	out := SessionInventory{Role: s.Role()}
	out.Requirements = InventoryRequirements{
		Client:                  inventoryRequirement(s.ListenRequirement()),
		Relay:                   inventoryRequirement(s.RelayRequirement()),
		ListenerFailed:          s.listenErr != nil,
		RelayCertificatesFailed: out.Role == RoleRelay && s.relayErr != nil,
	}
	if out.Role == RoleClient {
		out.Requirements.Egress = "unwired"
		if s.egress != nil {
			out.Requirements.Egress = inventoryRequirement(s.egress.Requirement())
		}
	}
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err := pgx.BeginTxFunc(ctx, s.store.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var role string
		if err := tx.QueryRow(ctx, `SELECT role FROM link_settings WHERE id`).Scan(&role); err != nil {
			return err
		}
		if role != out.Role {
			return ErrWrongRole
		}
		q := db.New(tx)
		var err error
		switch out.Role {
		case RoleRelay:
			out.Relay, err = s.relay.inventory(ctx, q)
		case RoleClient:
			out.Client, err = s.client.inventory(ctx, tx, orgID, userID)
		}
		return err
	})
	return out, err
}

func inventoryOffers(ds []Destination) []string {
	if len(ds) > MaxDestinations {
		return nil
	}
	out := make([]string, 0, len(ds))
	for _, d := range ds {
		if parsed, err := ParseDestinationString(d.String()); err != nil || parsed != d {
			return nil
		}
		out = append(out, d.String())
	}
	return out
}

func inventoryDestination(dest string, offered []string) InventoryDestination {
	d := InventoryDestination{Destination: dest}
	if offered != nil {
		allowed := slices.Contains(offered, dest)
		d.Allowed = &allowed
	}
	return d
}

func (c *Client) inventory(ctx context.Context, tx pgx.Tx, orgID, userID int64) (*ClientInventory, error) {
	grants, err := db.New(tx).ListLinkOrgGrants(ctx)
	if err != nil {
		return nil, err
	}
	out := &ClientInventory{OrgGrants: append([]int64{}, grants...), Services: []InventoryService{}}
	if err := tx.QueryRow(ctx, `SELECT ARRAY(SELECT organization_id FROM members WHERE user_id = $1 ORDER BY organization_id)`, userID).Scan(&out.GrantCandidates); err != nil {
		return nil, err
	}
	c.mu.Lock()
	out.State = c.status.State
	if out.State == StateConnected {
		if c.cur == nil || c.cur.IsClosed() {
			out.State = StateConnecting
		} else {
			out.Session = c.metrics.snapshot(c.status.Since, c.status.RelayVersion, c.relayEgress)
			if c.relayEgress {
				out.Offered = inventoryOffers(c.dests)
			}
		}
	}
	c.mu.Unlock()
	if !slices.Contains(grants, orgID) {
		return out, nil
	}
	rows, err := tx.Query(ctx, `SELECT d.application_id, d.host, d.port
		FROM app_link_destinations d
		JOIN applications a ON a.id = d.application_id
		JOIN environments e ON e.id = a.environment_id
		JOIN projects p ON p.id = e.project_id
		WHERE p.organization_id = $1 ORDER BY d.application_id, d.host, d.port`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var appID int64
		var d Destination
		if err := rows.Scan(&appID, &d.Host, &d.Port); err != nil {
			return nil, err
		}
		n := len(out.Services)
		if n == 0 || out.Services[n-1].ServiceID != appID {
			out.Services = append(out.Services, InventoryService{ServiceID: appID})
		}
		service := &out.Services[len(out.Services)-1]
		if parsed, err := ParseDestinationString(d.String()); err != nil || parsed != d {
			return nil, ErrBadDestination
		}
		service.Destinations = append(service.Destinations, inventoryDestination(d.String(), out.Offered))
	}
	return out, rows.Err()
}

func (r *Relay) inventory(ctx context.Context, q *db.Queries) (*RelayInventory, error) {
	dests, err := readLinkDestinations(ctx, q)
	if err != nil {
		return nil, err
	}
	peers, err := q.ListLinkPeers(ctx)
	if err != nil {
		return nil, err
	}
	out := &RelayInventory{Offered: inventoryOffers(dests), Peers: make([]PeerInventory, 0, len(peers))}
	for _, p := range peers {
		peer := PeerInventory{PeerID: p.ID, Name: p.Name, State: "disconnected"}
		r.observePeer(&peer, out.Offered)
		out.Peers = append(out.Peers, peer)
	}
	return out, nil
}

func (r *Relay) observePeer(peer *PeerInventory, offered []string) {
	// Do not create slots on a read or wait behind a peer check that needs
	// a database connection while this read holds one.
	r.reg.mu.Lock()
	slot := r.reg.slots[peer.PeerID]
	r.reg.mu.Unlock()
	if slot == nil {
		return
	}
	if !slot.mu.TryLock() {
		peer.State = "unknown"
		return
	}
	defer slot.mu.Unlock()
	s, ok := slot.live.(*relaySession)
	if !ok || s.mux.IsClosed() {
		return
	}
	metrics := s.metrics.Load()
	if metrics == nil {
		peer.State = StateConnecting
		return
	}
	peer.State = StateConnected
	peer.Session = metrics.snapshot(s.since, s.version, s.egress)
	manifest := s.services.Load()
	if !s.egress || manifest == nil {
		return
	}
	peer.Services = make([]InventoryService, 0, len(*manifest))
	for _, row := range *manifest {
		svc := InventoryService{ServiceID: row.ID, Destinations: make([]InventoryDestination, 0, len(row.Destinations))}
		for _, dest := range row.Destinations {
			svc.Destinations = append(svc.Destinations, inventoryDestination(dest, offered))
		}
		peer.Services = append(peer.Services, svc)
	}
}
