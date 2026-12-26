package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/panel"
)

const ingressPoll = 250 * time.Millisecond
const ingressObservationLimit = 2 * time.Second
const ingressValidationLimit = 12 * time.Second
const maxIngressValidations = 8
const ingressACMEALPN = "acme-tls/1"

var ErrIngressClosed = errors.New("no live ingress admission")

// IngressClientConfig explicitly attaches a single-host publisher and witness.
// Observe must authenticate the publisher response on the exact dial target.
// A nil config leaves the transport in legacy mode.
type IngressClientConfig struct {
	Host         string
	Observe      func(context.Context, string, string) (task, generation string, err error)
	BeforeOpen   func(ctx context.Context, task, generation string) error
	ObserveDrain func(context.Context, string, string) (task, generation string, err error)
	ValidateACME func(context.Context, string, string) (task string, err error)
}

type ingressHeader struct {
	Host string `json:"host"`
	Src  string `json:"src"`
}

type ingressReservation struct {
	peer   int64
	ranges string
}

func (a ingressReservation) permits(src netip.Addr) bool {
	if !src.IsValid() {
		return false
	}
	if a.ranges == "" {
		return true
	}
	for entry := range strings.SplitSeq(a.ranges, "\n") {
		if prefix, err := netip.ParsePrefix(entry); err == nil && prefix.Contains(src.Unmap()) {
			return true
		}
	}
	return false
}

func ingressReservations(ctx context.Context, q *db.Queries) (map[string]ingressReservation, error) {
	rows, err := q.ListRelayIngressReservations(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]ingressReservation, len(rows))
	for _, row := range rows {
		out[row.Host] = ingressReservation{peer: row.PeerID, ranges: row.AllowedIps}
	}
	return out, nil
}

type IngressReservationStatus struct {
	Host   string `json:"host"`
	Peer   string `json:"peer"`
	PeerID int64  `json:"peer_id"`
}

type IngressPeer struct {
	Name   string `json:"name"`
	PeerID int64  `json:"peer_id"`
}

func (s *Service) IngressReservationsSnapshot(ctx context.Context) (string, []IngressReservationStatus, []IngressPeer, error) {
	rows, err := s.store.pool.Query(ctx, `SELECT s.role, h.host, p.name, p.id
		FROM link_settings s
		LEFT JOIN link_peers p ON s.role = 'relay'
		LEFT JOIN link_ingress_hosts h ON p.id = h.peer_id
		WHERE s.id ORDER BY h.host, p.name`)
	if err != nil {
		return "", nil, nil, err
	}
	defer rows.Close()
	role := RoleOff
	out := make([]IngressReservationStatus, 0)
	peers := make([]IngressPeer, 0)
	seen := make(map[int64]bool)
	for rows.Next() {
		var host, peer *string
		var id *int64
		if err := rows.Scan(&role, &host, &peer, &id); err != nil {
			return "", nil, nil, err
		}
		if id != nil && !seen[*id] {
			seen[*id] = true
			peers = append(peers, IngressPeer{Name: *peer, PeerID: *id})
		}
		if host != nil {
			out = append(out, IngressReservationStatus{Host: *host, Peer: *peer, PeerID: *id})
		}
	}
	return role, out, peers, rows.Err()
}

func (s *Store) clientIngressAllowed(ctx context.Context, host string) (bool, error) {
	scope, err := s.clientIngressScope(ctx, host)
	return len(scope) != 0, err
}

func (s *Store) clientIngressScope(ctx context.Context, host string) (map[int64]int64, error) {
	rows, err := s.pool.Query(ctx, `SELECT a.id, p.organization_id, d.via_relay AND d.exposed AND d.tls
		AND NOT d.redirect_to_primary AND d.allowed_ips = '' AND g.org_id IS NOT NULL
		FROM domains d JOIN applications a ON a.id=d.application_id
		JOIN environments e ON e.id=a.environment_id JOIN projects p ON p.id=e.project_id
		JOIN link_settings s ON s.id AND s.role='client'
		LEFT JOIN link_org_grants g ON g.org_id=p.organization_id WHERE d.host=$1`, host)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	scope := make(map[int64]int64)
	allAllowed := true
	for rows.Next() {
		var appID, orgID int64
		var allowed bool
		if err := rows.Scan(&appID, &orgID, &allowed); err != nil {
			return nil, err
		}
		allAllowed = allAllowed && allowed
		scope[appID] = orgID
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !allAllowed {
		return nil, nil
	}
	return scope, nil
}

func (s *Store) ingressPreparationApp(ctx context.Context, host string) (org, app int64, err error) {
	return ingressPreparationApp(ctx, s.pool, host)
}

// SetIngressGrantGuard installs a nonblocking check before Start. Grant writers
// run it under the settings lock, which the ingress worker drains before Prepare.
func (s *Service) SetIngressGrantGuard(check func() error) { s.store.checkGrantRevocation = check }

func CheckIngressSelection(ctx context.Context, tx db.DBTX, host string, orgID, appID int64) error {
	if _, err := db.New(tx).LockLinkSettings(ctx); err != nil {
		return err
	}
	org, app, err := ingressPreparationApp(ctx, tx, host)
	if err != nil {
		return err
	}
	if org != orgID || app != appID {
		return errors.New("ingress preparation target changed")
	}
	return nil
}

func ingressPreparationApp(ctx context.Context, q db.DBTX, host string) (org, app int64, err error) {
	const query = `SELECT o.id, a.id, d.exposed AND d.tls AND NOT d.redirect_to_primary AND d.allowed_ips = ''
		AND g.org_id IS NOT NULL AND o.network_migrated_at IS NOT NULL AND o.network_name = 'krill-org-' || o.id::text
		AND a.placement_mode <> 'global'
		FROM domains d JOIN applications a ON a.id=d.application_id
		JOIN environments e ON e.id=a.environment_id JOIN projects p ON p.id=e.project_id
		JOIN organizations o ON o.id=p.organization_id
		JOIN link_settings s ON s.id AND s.role='client' AND s.paired_at IS NOT NULL
		LEFT JOIN link_org_grants g ON g.org_id=o.id WHERE d.host=$1`
	rows, err := q.Query(ctx, query, host)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	ineligible := errors.New("ingress preparation requires one eligible HTTPS application on a granted org network of a paired client")
	for rows.Next() {
		var gotOrg, gotApp int64
		var allowed bool
		if err := rows.Scan(&gotOrg, &gotApp, &allowed); err != nil {
			return 0, 0, err
		}
		if !allowed || (app != 0 && (app != gotApp || org != gotOrg)) {
			return 0, 0, ineligible
		}
		org, app = gotOrg, gotApp
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	if app == 0 {
		return 0, 0, ineligible
	}
	return org, app, nil
}

type relayIngressFlow struct {
	host       string
	src        netip.Addr
	peer       *relaySession
	validation bool
}

type relayIngress struct {
	mu                               sync.Mutex
	active                           map[net.Conn]relayIngressFlow
	ordinaryChecks, validationChecks int
}

func (r *Relay) checkIngress() {
	g := r.ingress
	g.mu.Lock()
	checking := maps.Clone(g.active)
	g.mu.Unlock()
	if len(checking) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, ingressObservationLimit)
	defer cancel()
	routes, err := ingressReservations(ctx, r.store.q)
	if err != nil && r.ctx.Err() == nil {
		slog.Warn("link: ingress reservations unavailable", "err", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for conn, flow := range checking {
		if g.active[conn] != flow {
			continue
		}
		a := routes[flow.host]
		allowed := flow.validation || a.permits(flow.src)
		if err != nil || r.tls.Load() == nil || a.peer != flow.peer.peerID || !allowed || !r.reg.registered(flow.peer.peerID, flow.peer) {
			_ = conn.SetDeadline(time.Now())
			_ = conn.Close()
			delete(g.active, conn)
		}
	}
}

func (r *Relay) serveGateway(conn net.Conn, src netip.AddrPort, release func()) {
	if r.ingress == nil {
		r.ServeConn(conn, src, release)
		return
	}
	defer conn.Close()
	raw, host, alpn, err := ingressHello(conn)
	t := r.tls.Load()
	if err != nil || t == nil {
		return
	}
	validation, allowed := ingressALPN(alpn)
	if !allowed || (validation && host == t.host) {
		return
	}
	if host == t.host {
		r.ServeConn(replayIngress(conn, raw), src, release)
		return
	}
	// The authenticated application hello must not occupy Link's handshake queue while waiting for PostgreSQL.
	release()
	peer := r.admitIngress(conn, host, src.Addr(), validation)
	if peer == nil {
		return
	}
	defer func() {
		r.ingress.mu.Lock()
		delete(r.ingress.active, conn)
		r.ingress.mu.Unlock()
	}()
	st, err := peer.mux.OpenStream()
	if err != nil {
		return
	}
	defer st.Close()
	kind := StreamIngress
	if validation {
		kind = StreamIngressValidation
		_ = conn.SetDeadline(time.Now().Add(ingressValidationLimit))
	}
	_ = st.SetWriteDeadline(time.Now().Add(HeaderTimeout))
	if WriteHeader(st, kind, ingressHeader{Host: host, Src: src.String()}) != nil {
		return
	}
	_ = st.SetWriteDeadline(time.Time{})
	if validation {
		_ = st.SetDeadline(time.Now().Add(ingressValidationLimit))
	}
	joinIngress(replayIngress(conn, raw), st, peer.ctx.Done())
}

func ingressPeerBudget() int {
	return min(maxPending, max(0, (MaxStreamsPerPeer-streamsReserved)/2))
}

func (r *Relay) admitIngress(conn net.Conn, host string, src netip.Addr, validation bool) *relaySession {
	g := r.ingress
	if !src.IsValid() {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.ctx, ingressObservationLimit)
	defer cancel()
	g.mu.Lock()
	checks, checkLimit := &g.ordinaryChecks, max(1, min(8, int(r.store.pool.Config().MaxConns)-1))
	if validation {
		checks, checkLimit = &g.validationChecks, maxIngressValidations
	}
	if *checks >= checkLimit {
		g.mu.Unlock()
		return nil
	}
	*checks++
	g.mu.Unlock()
	routes, err := ingressReservations(ctx, r.store.q)
	g.mu.Lock()
	defer g.mu.Unlock()
	*checks--
	a, ok := routes[host]
	limit := maxPending
	if !validation {
		limit -= maxIngressValidations
	}
	if err != nil || !ok || ctx.Err() != nil || r.tls.Load() == nil || len(g.active) >= limit || (!validation && !a.permits(src)) {
		return nil
	}
	if validation {
		used := 0
		for _, flow := range g.active {
			if flow.validation {
				used++
			}
		}
		if used >= maxIngressValidations {
			return nil
		}
	}
	peer, ok := r.reg.live(a.peer).(*relaySession)
	if !ok || !peer.ingress || (validation && !peer.ingressACME) || peer.ctx.Err() != nil {
		return nil
	}
	budget, hardLimit := ingressPeerBudget(), MaxStreamsPerPeer
	if !validation && peer.ingressACME {
		reserved := min(maxIngressValidations, budget)
		budget -= reserved
		hardLimit -= reserved
	}
	used := 0
	for _, flow := range g.active {
		if flow.peer == peer {
			used++
		}
	}
	if used >= budget || peer.mux.NumStreams() >= hardLimit {
		return nil
	}
	g.active[conn] = relayIngressFlow{host: host, src: src, peer: peer, validation: validation}
	return peer
}

type ingressPin struct {
	mux              *yamux.Session
	task, generation string
}

type clientIngress struct {
	cfg                    IngressClientConfig
	addr                   string
	store                  *Store
	mu                     sync.Mutex
	pin                    ingressPin
	proofStarted, provenAt time.Time
	draining               bool
	active                 map[net.Conn]struct{}

	validationMu sync.Mutex
	validating   map[net.Conn]validationFlow
}

type validationFlow struct {
	mux  *yamux.Session
	task string
}

func (g *clientIngress) observe(ctx context.Context, mux *yamux.Session) (ingressPin, bool, error) {
	if mux == nil || mux.IsClosed() || g.cfg.Observe == nil {
		return ingressPin{}, false, ErrIngressClosed
	}
	probe, cancel := context.WithTimeout(ctx, ingressObservationLimit)
	ok, err := g.store.clientIngressAllowed(probe, g.cfg.Host)
	if err != nil || !ok {
		cancel()
		return ingressPin{}, false, errors.Join(ErrIngressClosed, err)
	}
	task, generation, err := g.cfg.Observe(probe, g.addr, g.cfg.Host)
	cancel()
	draining := err != nil && g.cfg.ObserveDrain != nil && g.pin.mux == mux
	if draining {
		probe, cancel := context.WithTimeout(ctx, ingressObservationLimit)
		defer cancel()
		ok, err = g.store.clientIngressAllowed(probe, g.cfg.Host)
		if err != nil || !ok {
			return ingressPin{}, false, errors.Join(ErrIngressClosed, err)
		}
		task, generation, err = g.cfg.ObserveDrain(probe, g.addr, g.cfg.Host)
	}
	if err != nil {
		return ingressPin{}, false, err
	}
	if task == "" || generation == "" || mux.IsClosed() {
		return ingressPin{}, false, ErrIngressClosed
	}
	return ingressPin{mux: mux, task: task, generation: generation}, draining, nil
}

type IngressAdmissionSnapshot struct {
	State, Reason    string
	Task, Generation string
	ProofStarted     time.Time
	ObservedAt       time.Time
	FreshUntil       time.Time
	session          *yamux.Session
}

func (a IngressAdmissionSnapshot) SameOpenAdmission(b IngressAdmissionSnapshot) bool {
	return a.State == "open" && b.State == "open" && a.session != nil && a.session == b.session &&
		a.Task == b.Task && a.Generation == b.Generation
}

func (s *Service) IngressAdmissionSnapshot() IngressAdmissionSnapshot {
	g := s.client.ingress
	if g == nil || s.Role() != RoleClient || s.ctx.Err() != nil {
		return IngressAdmissionSnapshot{State: "unknown", Reason: "runtime_unavailable"}
	}
	if !g.mu.TryLock() {
		return IngressAdmissionSnapshot{State: "unknown", Reason: "observation_in_progress"}
	}
	defer g.mu.Unlock()
	s.client.mu.Lock()
	mux := s.client.cur
	s.client.mu.Unlock()
	if mux == nil || mux.IsClosed() {
		return IngressAdmissionSnapshot{State: "closed", Reason: "session_disconnected"}
	}
	if g.pin.mux != mux || g.provenAt.IsZero() {
		return IngressAdmissionSnapshot{State: "closed", Reason: "not_admitted"}
	}
	out := IngressAdmissionSnapshot{
		Task: g.pin.task, Generation: g.pin.generation, ProofStarted: g.proofStarted, ObservedAt: g.provenAt,
		FreshUntil: g.provenAt.Add(ingressObservationLimit), session: mux,
	}
	switch {
	case !time.Now().Before(out.FreshUntil):
		out.State, out.Reason = "unknown", "proof_stale"
	case g.draining:
		out.State, out.Reason = "closed", "draining"
	default:
		out.State, out.Reason = "open", "confirmed"
	}
	return out
}

func (g *clientIngress) invalidateLocked() {
	g.pin = ingressPin{}
	g.proofStarted, g.provenAt, g.draining = time.Time{}, time.Time{}, false
	for conn := range g.active {
		_ = conn.Close()
		delete(g.active, conn)
	}
}

func (g *clientIngress) validLocked(ctx context.Context, mux *yamux.Session, newFlow bool) bool {
	if mux == nil || g.pin.mux != mux {
		return false
	}
	started := time.Now()
	observed, draining, err := g.observe(ctx, mux)
	if err != nil || observed != g.pin {
		g.invalidateLocked()
		return false
	}
	g.proofStarted, g.provenAt, g.draining = started, time.Now(), draining
	return !draining || !newFlow
}

// ConfirmIngress opens admission only after re-observing a live, guarded
// serving task. A reconnection, revoked selection, or changed proof needs a
// separate confirmation; there is no automatic reopening.
func (s *Service) ConfirmIngress(ctx context.Context) error {
	g := s.client.ingress
	if g == nil || s.Role() != RoleClient {
		return ErrIngressClosed
	}
	s.client.mu.Lock()
	mux := s.client.cur
	s.client.mu.Unlock()
	g.mu.Lock()
	defer g.mu.Unlock()
	started := time.Now()
	proof, draining, err := g.observe(ctx, mux)
	observedAt := time.Now()
	if err != nil || g.pin != proof {
		g.invalidateLocked()
	}
	if draining {
		if err == nil && g.pin == proof {
			g.proofStarted, g.provenAt, g.draining = started, observedAt, true
		}
		return ErrIngressClosed
	}
	if err == nil && g.cfg.BeforeOpen != nil {
		ctx, cancel := context.WithTimeout(ctx, ingressObservationLimit)
		err = g.cfg.BeforeOpen(ctx, proof.task, proof.generation)
		cancel()
		if err != nil {
			g.invalidateLocked()
		}
	}
	if err == nil {
		g.pin = proof
		g.proofStarted, g.provenAt, g.draining = started, observedAt, false
	}
	return err
}

func ingressALPN(alpn []string) (validation, allowed bool) {
	validation = slices.Contains(alpn, ingressACMEALPN)
	return validation, !validation || len(alpn) == 1
}

func (g *clientIngress) serve(ctx context.Context, mux *yamux.Session, st *yamux.Stream, body []byte, validation bool) {
	var h ingressHeader
	if json.Unmarshal(body, &h) != nil || h.Host != g.cfg.Host {
		return
	}
	raw, host, alpn, err := ingressHello(st)
	acme, allowed := ingressALPN(alpn)
	if err != nil || host != h.Host || !allowed || acme != validation {
		return
	}
	if validation {
		if _, err := netip.ParseAddrPort(h.Src); err == nil {
			g.serveValidation(ctx, mux, st, raw)
		}
		return
	}
	conn := g.dial(ctx, mux)
	if conn == nil {
		return
	}
	defer func() {
		g.mu.Lock()
		delete(g.active, conn)
		g.mu.Unlock()
	}()
	joinIngress(replayIngress(st, raw), conn, mux.CloseChan())
}

func (g *clientIngress) dial(ctx context.Context, mux *yamux.Session) net.Conn {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.pin.mux != mux || len(g.active) >= maxPending {
		return nil
	}
	probe, cancel := context.WithTimeout(ctx, ingressObservationLimit)
	conn, err := (&net.Dialer{}).DialContext(probe, "tcp", g.addr)
	cancel()
	if err != nil {
		g.invalidateLocked()
		return nil
	}
	// Check the serving task on the far side of the dial before sending bytes.
	if !g.validLocked(ctx, mux, true) {
		_ = conn.Close()
		return nil
	}
	g.active[conn] = struct{}{}
	return conn
}

func (g *clientIngress) observeValidation(ctx context.Context) (string, error) {
	if g.cfg.ValidateACME == nil {
		return "", ErrIngressClosed
	}
	ok, err := g.store.clientIngressAllowed(ctx, g.cfg.Host)
	if err != nil || !ok {
		return "", ErrIngressClosed
	}
	return g.cfg.ValidateACME(ctx, g.addr, g.cfg.Host)
}

func (g *clientIngress) serveValidation(ctx context.Context, mux *yamux.Session, st *yamux.Stream, raw []byte) {
	if g.cfg.ValidateACME == nil || mux.IsClosed() {
		return
	}
	conn, err := func() (net.Conn, error) {
		g.validationMu.Lock()
		defer g.validationMu.Unlock()
		if len(g.validating) >= maxIngressValidations {
			return nil, ErrIngressClosed
		}
		probe, cancel := context.WithTimeout(ctx, ingressObservationLimit)
		defer cancel()
		dialed, err := (&net.Dialer{}).DialContext(probe, "tcp", g.addr)
		if err != nil {
			return nil, err
		}
		task, err := g.observeValidation(probe)
		if err != nil || task == "" || mux.IsClosed() {
			_ = dialed.Close()
			return nil, ErrIngressClosed
		}
		if g.validating == nil {
			g.validating = make(map[net.Conn]validationFlow)
		}
		g.validating[dialed] = validationFlow{mux: mux, task: task}
		return dialed, nil
	}()
	if err != nil {
		return
	}
	defer func() {
		_ = conn.Close()
		g.validationMu.Lock()
		delete(g.validating, conn)
		g.validationMu.Unlock()
	}()
	deadline := time.Now().Add(ingressValidationLimit)
	_ = st.SetDeadline(deadline)
	_ = conn.SetDeadline(deadline)
	joinIngress(replayIngress(st, raw), conn, mux.CloseChan())
}

func (g *clientIngress) checkValidation(ctx context.Context) {
	g.validationMu.Lock()
	defer g.validationMu.Unlock()
	if len(g.validating) == 0 {
		return
	}
	probe, cancel := context.WithTimeout(ctx, ingressObservationLimit)
	defer cancel()
	task, err := g.observeValidation(probe)
	for conn, flow := range g.validating {
		if err != nil || flow.mux.IsClosed() || task != flow.task {
			_ = conn.Close()
			delete(g.validating, conn)
		}
	}
}

func (s *Service) watchIngress() {
	defer close(s.ingressDone)
	tick := time.NewTicker(ingressPoll)
	defer tick.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-tick.C:
		}
		if s.relay.ingress != nil {
			s.relay.checkIngress()
		}
		if g := s.client.ingress; g != nil {
			g.checkValidation(s.ctx)
			g.mu.Lock()
			g.validLocked(s.ctx, g.pin.mux, false)
			g.mu.Unlock()
		}
	}
}

func validIngressHost(host string) bool {
	normal, err := panel.NormalizeHost(host)
	return err == nil && normal == host
}

func ingressHello(conn net.Conn) ([]byte, string, []string, error) {
	_ = conn.SetReadDeadline(time.Now().Add(HeaderTimeout))
	raw, host, alpn, err := readIngressClientHello(conn)
	_ = conn.SetReadDeadline(time.Time{})
	return raw, host, alpn, err
}

func replayIngress(conn net.Conn, raw []byte) net.Conn {
	return &replayConn{Conn: conn, reader: io.MultiReader(bytes.NewReader(raw), conn)}
}

func joinIngress(a, b net.Conn, done <-chan struct{}) {
	var up, down atomic.Int64
	splice(a, b, &up, &down, done)
}
