package link

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/panel"
)

// Sidecar reconciliation timing; variables for tests.
var (
	sidecarConverge = 3 * time.Minute
	sidecarPoll     = time.Second
	egressReconcile = time.Minute            // periodic pass: networks of deleted apps
	indexRefreshMin = 250 * time.Millisecond // a missed address refreshes at most this often
)

// ErrUnknownSource refuses a connection whose addresses are not an app's task
// talking to the sidecar on that app's egress network.
var ErrUnknownSource = errors.New("the connection does not come from a task of the app whose egress network it arrived on")

// ErrEgressUnsupported: the docker engine cannot manage the egress networks
// and the sidecar.
var ErrEgressUnsupported = errors.New("the docker engine cannot manage the link's egress sidecar")

// egressEngine is what egress needs from the docker engine.
type egressEngine interface {
	docker.Engine
	docker.PrefixNetworks
	docker.SwarmObjects
}

// Egress runs a client's egress: it reconciles the egress networks and the
// sidecar, identifies the app behind each connection the sidecar hands over
// and decides it, and opens the egress stream through the link.
type Egress struct {
	svc   *Service
	store *Store
	eng   egressEngine
	nets  docker.PrefixNetworks // eng; apart so identification can be tested alone
	ctx   context.Context
	names egressNames

	providerURL string // the sidecar's dynamic configuration, on Krill's UI listener
	token       string
	upstream    string // the link listener, as the sidecar reaches it
	upErr       error  // why the sidecar cannot reach Krill

	recMu sync.Mutex // one reconcile at a time
	kick  chan struct{}

	mu        sync.Mutex
	preparing map[int64]prepared
	idx       egressIndex
	idxAt     time.Time
	refreshMu sync.Mutex

	traffic *traffic
	streams map[int64]int // open egress streams per app, under mu
	total   int

	manifestMu sync.Mutex // one manifest publication at a time
}

// Egress stream bounds on a client: the relay closes the whole session past
// MaxStreamsPerPeer, so one app must not take the others' streams with it.
var (
	maxAppStreams   = 256
	streamsReserved = 64 // the control stream and streams still closing
)

// takeStream reserves an egress stream for an app, false when the app or
// the session is at its bound.
func (e *Egress) takeStream(appID int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	limit := MaxStreamsPerPeer - streamsReserved
	if e.svc != nil && e.svc.client.ingress != nil {
		// Relay ingress and client egress can open streams concurrently on the same mux.
		limit -= ingressPeerBudget()
	}
	if e.streams[appID] >= maxAppStreams || e.total >= limit {
		return false
	}
	e.streams[appID]++
	e.total++
	return true
}

func (e *Egress) dropStream(appID int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.streams[appID]--
	e.total--
	if e.streams[appID] <= 0 {
		delete(e.streams, appID)
	}
}

// decisionTimeout bounds reading one connection's grant and selection.
const decisionTimeout = 5 * time.Second

// ErrEgressBusy refuses a connection over the app's or the session's
// stream bound.
var ErrEgressBusy = errors.New("too many open egress connections")

// NewEgress wires egress into the link service. eng must manage networks,
// services and Swarm secrets (the real engine); gatewaySecret is the
// gateway's stored secret the sidecar's token is derived from.
func NewEgress(svc *Service, eng docker.Engine, gatewaySecret string) (*Egress, error) {
	ee, ok := eng.(egressEngine)
	if !ok {
		return nil, ErrEgressUnsupported
	}
	e := &Egress{svc: svc, store: svc.store, eng: ee, nets: ee, ctx: svc.ctx, names: defaultNames, token: EgressToken(gatewaySecret),
		kick: make(chan struct{}, 1), preparing: map[int64]prepared{}, traffic: newTraffic(), streams: map[int64]int{}}
	ui, err := panel.Upstream(svc.cfg.AdvertiseAddr, svc.cfg.ListenAddr)
	if err == nil {
		e.providerURL = ui + EgressConfigPath
		e.upstream, err = Upstream(svc.cfg.AdvertiseAddr, svc.cfg.ListenAddr, svc.cfg.LinkListenAddr)
	}
	e.upErr = err
	svc.mu.Lock()
	svc.egress = e
	svc.mu.Unlock()
	return e, nil
}

// Requirement explains why the sidecar cannot reach Krill (the same needs as
// a relay's gateway), nil when it can.
func (e *Egress) Requirement() error { return e.upErr }

// Token is the sidecar's provider token.
func (e *Egress) Token() string { return e.token }

// Run reconciles the sidecar at start, whenever kicked, and periodically,
// until the service closes.
func (e *Egress) Run() {
	t := time.NewTicker(egressReconcile)
	defer t.Stop()
	for {
		ctx, cancel := context.WithTimeout(e.ctx, sidecarConverge+time.Minute)
		if err := e.reconcile(ctx, nil); err != nil && e.ctx.Err() == nil {
			slog.Error("link: egress sidecar reconcile failed", "err", err)
		}
		cancel()
		e.publishManifest(e.ctx)
		select {
		case <-e.ctx.Done():
			return
		case <-e.kick:
		case <-t.C:
		}
	}
}

// Kick asks for a reconcile soon.
func (e *Egress) Kick() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

// Prepare implements deploy.EgressHook: it creates the app's egress network
// and has the sidecar answer for dests there, and returns once the sidecar's
// task with them runs.
func (e *Egress) Prepare(ctx context.Context, appID, deploymentID int64, dests []string) error {
	req := &prepareReq{app: appID}
	for _, s := range dests {
		d, err := ParseDestinationString(s)
		if err != nil {
			return fmt.Errorf("destination %q: %w", s, err)
		}
		req.dests = append(req.dests, d)
	}
	e.mu.Lock()
	e.preparing[appID] = prepared{deployment: deploymentID, dests: req.dests}
	e.mu.Unlock()
	if len(req.dests) == 0 {
		// An existing service can be recreated even when the new selection is
		// empty. Guard its existing attachment without creating a network or
		// requiring a functioning sidecar for an unrelated deploy.
		return nil
	}
	return e.reconcile(ctx, req)
}

// prepared is a Prepare whose deploy has not reported back: its names stay
// on the sidecar until the app's service carries them (or the deploy ends).
type prepared struct {
	deployment int64
	dests      []Destination

	baselineSet  bool
	serviceFound bool
	serviceID    string
	forceUpdate  uint64
}

// Changed implements deploy.EgressHook: one deployment attempt of the app
// finished. Only that attempt may clear its Prepare; an older background
// watch can finish after a newer deploy has already prepared the same app.
func (e *Egress) Changed(appID, deploymentID int64) {
	e.mu.Lock()
	if p, ok := e.preparing[appID]; ok && p.deployment == deploymentID {
		delete(e.preparing, appID)
	}
	e.mu.Unlock()
	e.Kick()
}

// settlePrepared records the generation present before a deploy, then forgets
// the guard only after the target generation is visible: a newer ForceUpdate
// on the same service, or a replacement service ID after a mode change.
func (e *Egress) settlePrepared(nets []docker.PrefixNetwork) {
	byApp := make(map[int64]docker.PrefixNetwork, len(nets))
	for _, n := range nets {
		if id, ok := e.names.appOf(n.Name); ok {
			byApp[id] = n
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, p := range e.preparing {
		n := byApp[id]
		svc := e.names.appService(id)
		curID, found := n.ServiceID[svc]
		curForce := n.ForceUpdate[svc]
		if !p.baselineSet {
			p.baselineSet = true
			p.serviceFound = found
			p.serviceID = curID
			p.forceUpdate = curForce
			e.preparing[id] = p
			continue
		}
		if found && (!p.serviceFound || curID != p.serviceID || curForce > p.forceUpdate) {
			delete(e.preparing, id)
		}
	}
}

func (e *Egress) preparingSet() map[int64][]Destination {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := map[int64][]Destination{}
	for id, p := range e.preparing {
		out[id] = p.dests
	}
	return out
}

// reconcile brings the egress networks and the sidecar in line with the
// apps: the sidecar stays on every network an app uses, with that app's names;
// once nothing uses a network the sidecar leaves it and it is removed; with
// none left the sidecar itself is removed. Removing it any earlier would let
// the names resolve to the real addresses.
func (e *Egress) reconcile(ctx context.Context, prep *prepareReq) error {
	e.recMu.Lock()
	defer e.recMu.Unlock()
	if prep != nil {
		if _, err := e.eng.NetworkEnsure(ctx, e.names.network(prep.app)); err != nil {
			return fmt.Errorf("create the egress network: %w", err)
		}
	}
	nets, err := e.eng.PrefixNetworks(ctx, e.names.netPrefix)
	if err != nil {
		return fmt.Errorf("list the egress networks: %w", err)
	}
	e.setIndex(nets)
	apps, err := e.store.egressApps(ctx)
	if err != nil {
		return err
	}
	saved := map[int64][]Destination{}
	if e.svc.Role() == RoleClient {
		for id, a := range apps {
			if a.Granted {
				saved[id] = a.Saved
			}
		}
	}
	var ids []int64
	for _, n := range nets {
		if id, ok := e.names.appOf(n.Name); ok {
			ids = append(ids, id)
		}
	}
	existing, err := e.store.existingApps(ctx, ids)
	if err != nil {
		return err
	}
	applied, err := e.store.appliedSelections(ctx, ids)
	if err != nil {
		return err
	}
	served, err := e.store.served(ctx)
	if err != nil {
		return err
	}
	snapshot := planInput{nets: nets, saved: saved, applied: applied, preparing: e.preparingSet(), served: served, existing: existing, prep: prep}
	plan := planSidecar(e.names, snapshot)
	if e.checkEndpointHolds(ctx, nets, plan) {
		plan = planSidecar(e.names, snapshot)
	}
	if len(plan.Keep) == 0 {
		if err := e.removeSidecar(ctx); err != nil {
			return err
		}
		e.removeNetworks(ctx, plan.Unused)
		return nil
	}
	unlock, err := e.lockRetirements(ctx, &plan)
	if err != nil {
		return fmt.Errorf("recheck the served-name floors: %w", err)
	}
	defer unlock()
	// Recorded before the sidecar answers for them: a name the sidecar ever
	// answered for is never dropped by a later reconcile that lost track of
	// why (a restart, a label rewritten by a domain change).
	for id, ds := range plan.Record {
		if err := e.store.recordServed(ctx, id, ds, false); err != nil {
			return fmt.Errorf("record the sidecar's names: %w", err)
		}
	}
	if prep != nil {
		if err := e.store.recordServed(ctx, prep.app, prep.dests, true); err != nil {
			return fmt.Errorf("record prepared sidecar names: %w", err)
		}
	}
	if e.upErr != nil {
		return fmt.Errorf("the egress sidecar cannot reach Krill: %w", e.upErr)
	}
	in := plan.input(e.providerURL, e.token)
	in.Name = e.names.sidecar
	spec, static := sidecarSpec(in)
	labels := map[string]string{sidecarObjectLabel: e.names.objects}
	if err := e.eng.SecretEnsure(ctx, spec.Secrets[0].Name, static, labels); err != nil {
		return fmt.Errorf("store the sidecar configuration: %w", err)
	}
	changed, err := e.deploySidecar(ctx, spec)
	if err != nil {
		return err
	}
	if changed {
		if err := e.eng.PruneObjects(ctx, sidecarObjectLabel, e.names.objects, []string{spec.Secrets[0].Name}); err != nil {
			slog.Warn("link: prune old sidecar configurations failed", "err", err)
		}
		if nets, err := e.eng.PrefixNetworks(ctx, e.names.netPrefix); err == nil {
			e.setIndex(nets)
		}
	}
	e.settlePrepared(nets)
	// The sidecar no longer answers for these: forget them.
	for id, ds := range plan.Retire {
		if err := e.store.retireServed(ctx, id, ds); err != nil {
			slog.Warn("link: forget retired sidecar names failed", "app", id, "err", err)
		}
	}
	for _, id := range plan.Detach {
		if err := e.detachNetwork(ctx, id, nets); err != nil {
			slog.Warn("link: detach an app's egress network failed", "app", id, "err", err)
		}
	}
	e.removeNetworks(ctx, plan.Unused)
	return nil
}

// checkEndpointHolds checks only plans that would remove interception or
// detach. An old container can remain on the overlay after its manager task
// record disappears, even when the replacement service already runs.
func (e *Egress) checkEndpointHolds(ctx context.Context, nets []docker.PrefixNetwork, plan sidecarPlan) (changed bool) {
	inspector, ok := e.eng.(docker.NetworkEndpointInspector)
	if !ok {
		return false
	}
	for i := range nets {
		n := &nets[i]
		id, owned := e.names.appOf(n.Name)
		if !owned || (len(plan.Retire[id]) == 0 && !slices.Contains(plan.Detach, id) && !slices.Contains(plan.Unused, n.Name)) {
			continue
		}
		var observed []string
		for _, task := range n.Tasks {
			if task.Service != e.names.sidecar && task.IP != "" {
				observed = append(observed, task.IP)
			}
		}
		other, err := inspector.NetworkHasOtherEndpoints(ctx, n.Name, e.names.sidecar, observed)
		if other || err != nil {
			n.OtherEndpoints = true
			changed = true
		}
		if err != nil {
			slog.Warn("link: keep the egress network and aliases; endpoint check failed", "network", n.Name, "err", err)
		}
	}
	return changed
}

// lockRetirements linearizes alias removal with saves and Prepare. A plan
// computed before a re-selection must not remove the alias even when its
// eventual row delete would be rejected by the updated deployment floor.
func (e *Egress) lockRetirements(ctx context.Context, plan *sidecarPlan) (func(), error) {
	var keys []string
	unlock := func() {
		for _, key := range keys {
			oplock.Release(key)
		}
	}
	for id := range plan.Retire {
		key := oplock.AppRouting(id)
		// Reconciliation already holds recMu; Prepare acquires it after
		// AppRouting. Preserve the aliases instead of waiting for the lock.
		if oplock.TryAcquire(key) {
			keys = append(keys, key)
		} else {
			plan.retain(e.names.network(id), id, func(servedRec) bool { return true })
		}
	}
	if len(keys) == 0 {
		return unlock, nil
	}
	current, err := e.store.served(ctx)
	if err != nil {
		unlock()
		return nil, err
	}
	for id := range plan.Retire {
		plan.retain(e.names.network(id), id, func(r servedRec) bool {
			return !slices.Contains(current[id], r)
		})
	}
	return unlock, nil
}

func (e *Egress) detachNetwork(ctx context.Context, id int64, nets []docker.PrefixNetwork) error {
	detacher, ok := e.eng.(docker.ServiceNetworkDetacher)
	if !ok {
		return ErrEgressUnsupported
	}
	key := oplock.AppRouting(id)
	// Prepare takes recMu under AppRouting. Never wait for that lock here.
	if !oplock.TryAcquire(key) {
		return nil
	}
	defer oplock.Release(key)
	// A selection save may have run while the sidecar converged. Do not
	// detach against that stale plan. A concurrent Swarm rollout is guarded
	// separately by the service ID, ForceUpdate and versioned update.
	if e.svc.Role() == RoleClient {
		_, org, exists, err := e.store.appPath(ctx, id)
		if err != nil || !exists {
			return err
		}
		granted, err := e.store.Granted(ctx, org)
		if err != nil {
			return err
		}
		if granted {
			if saved, err := e.store.AppDestinations(ctx, id); err != nil || len(saved) != 0 {
				return err
			}
		}
	}
	if _, pending := e.preparingSet()[id]; pending {
		return nil
	}
	// A save and a second removal could leave saved empty yet advance the
	// floor. Require the proof of retirement to still hold under the lock.
	applied, err := e.store.appliedSelections(ctx, []int64{id})
	if err != nil {
		return err
	}
	served, err := e.store.served(ctx)
	if err != nil {
		return err
	}
	a := applied[id]
	if a.id == 0 || len(a.dests) != 0 || slices.ContainsFunc(served[id], func(s servedRec) bool { return a.id <= s.floor }) {
		return nil
	}
	name := e.names.network(id)
	at := slices.IndexFunc(nets, func(n docker.PrefixNetwork) bool { return n.Name == name })
	if at < 0 {
		return nil
	}
	n, svc := nets[at], e.names.appService(id)
	changed, err := detacher.ServiceDetachNetwork(ctx, n.ServiceID[svc], n.ForceUpdate[svc], name)
	if changed {
		// A later snapshot owns cleanup. In particular, a failed detach can
		// roll back; the previous spec and old tasks both keep the aliases.
		e.Kick()
	}
	return err
}

// deploySidecar deploys spec unless the running sidecar already has it and
// is settled, and waits for its new task; it reports whether it deployed.
func (e *Egress) deploySidecar(ctx context.Context, spec docker.ServiceSpec) (bool, error) {
	before, err := e.eng.ServiceProgress(ctx, e.names.sidecar, nil)
	if err != nil {
		return false, fmt.Errorf("read the sidecar's tasks: %w", err)
	}
	if before.Found && before.Running < int(spec.Replicas) && docker.UpdateSettled(before.UpdateState) {
		// Fewer tasks than it should have — scaled down by hand, or tasks
		// failing. With none, the names resolve to the real addresses
		// (Docker's DNS falls back), so this is redeployed now.
		slog.Error("link: the egress sidecar runs fewer tasks than it should; redeploying it", "running", before.Running, "want", int(spec.Replicas))
	} else if before.Found && docker.UpdateSettled(before.UpdateState) {
		if cur, found, err := e.eng.ServiceLabels(ctx, e.names.sidecar); err == nil && found {
			if h := spec.Labels[sidecarHashLabel]; h != "" && cur[sidecarHashLabel] == h {
				return false, nil
			}
		}
	}
	var baseline []string
	if before.Found {
		baseline = before.TaskIDs
	}
	slog.Info("link: deploying the egress sidecar", "networks", len(spec.Networks))
	if err := e.eng.ServiceDeploy(ctx, spec); err != nil {
		return false, fmt.Errorf("deploy the egress sidecar: %w", err)
	}
	if err := waitService(ctx, e.eng, e.names.sidecar, baseline); err != nil {
		return true, err
	}
	slog.Info("link: egress sidecar deployed", "networks", len(spec.Networks))
	return true, nil
}

// waitService polls until a task of name outside baseline runs and Swarm
// has completed the update (as traefik.Reconcile waits for the gateway).
func waitService(ctx context.Context, eng docker.Engine, name string, baseline []string) error {
	cctx, cancel := context.WithTimeout(ctx, sidecarConverge)
	defer cancel()
	var lastErr error
	for first := true; ; first = false {
		p, err := eng.ServiceProgress(cctx, name, baseline)
		switch {
		case err != nil:
			lastErr = err
		case p.Found && !first && strings.HasPrefix(p.UpdateState, "rollback"):
			return fmt.Errorf("%s update rolled back by Swarm", name)
		case p.Found && p.Desired > 0 && p.Running >= p.Desired && docker.UpdateSettled(p.UpdateState):
			return nil
		}
		select {
		case <-cctx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if lastErr != nil {
				return fmt.Errorf("%s did not start within %s: %w", name, sidecarConverge, lastErr)
			}
			return fmt.Errorf("%s did not start within %s (see docker service ps %s)", name, sidecarConverge, name)
		case <-time.After(sidecarPoll):
		}
	}
}

// removeSidecar removes the sidecar service and its configurations.
func (e *Egress) removeSidecar(ctx context.Context) error {
	st, err := e.eng.ServiceState(ctx, e.names.sidecar)
	if err != nil {
		return fmt.Errorf("read the sidecar: %w", err)
	}
	if st.Found {
		slog.Info("link: no app uses an egress network any more; removing the egress sidecar")
		if err := e.eng.ServiceRemove(ctx, e.names.sidecar); err != nil {
			return fmt.Errorf("remove the egress sidecar: %w", err)
		}
	}
	if err := e.eng.PruneObjects(ctx, sidecarObjectLabel, e.names.objects, nil); err != nil {
		slog.Warn("link: prune sidecar configurations failed", "err", err)
	}
	return nil
}

// removeNetworks removes egress networks nothing uses; one still in use (a
// task shutting down) is tried again on a later pass.
func (e *Egress) removeNetworks(ctx context.Context, names []string) {
	for _, n := range names {
		if err := e.eng.NetworkRemove(ctx, n); err != nil {
			slog.Info("link: egress network not removed yet", "network", n, "err", err)
			continue
		}
		slog.Info("link: egress network removed", "network", n)
		if id, ok := e.names.appOf(n); ok {
			if err := e.store.q.DeleteLinkEgressServedApp(ctx, id); err != nil {
				slog.Warn("link: forget the sidecar's names of a removed network failed", "app", id, "err", err)
			}
		}
	}
}

func (e *Egress) setIndex(nets []docker.PrefixNetwork) {
	x := buildIndex(e.names, nets)
	e.mu.Lock()
	e.idx, e.idxAt = x, time.Now()
	e.mu.Unlock()
}

// identify finds the app behind a connection from the sidecar: its PROXY
// destination is the sidecar's address on that app's egress network, and its
// source must be a task of that app on that network. A miss refreshes the
// addresses once (a task that just started), then refuses.
func (e *Egress) identify(ctx context.Context, src, dst netip.Addr) (int64, error) {
	e.mu.Lock()
	x, at := e.idx, e.idxAt
	e.mu.Unlock()
	if id, ok := x.lookup(src, dst); ok {
		return id, nil
	}
	e.refreshMu.Lock()
	defer e.refreshMu.Unlock()
	e.mu.Lock()
	x, now := e.idx, e.idxAt
	e.mu.Unlock()
	// Someone refreshed while this waited: that is this miss's refresh.
	if now.Equal(at) && time.Since(now) >= indexRefreshMin {
		nets, err := e.nets.PrefixNetworks(ctx, e.names.netPrefix)
		if err != nil {
			return 0, fmt.Errorf("list the egress networks: %w", err)
		}
		e.setIndex(nets)
		e.mu.Lock()
		x = e.idx
		e.mu.Unlock()
	}
	if id, ok := x.lookup(src, dst); ok {
		return id, nil
	}
	return 0, ErrUnknownSource
}

// serveConn serves one connection the sidecar handed to the link listener:
// the app's TLS stream, unopened. Krill identifies the app, reads the SNI
// itself and lets the connection through only when the session is up, the
// app's organization is granted and (SNI, port) is both in the app's saved
// selection and on the relay's list; anything else is reset, and never
// reaches the destination by another way.
func (e *Egress) serveConn(conn net.Conn, hdr ProxyHeader, release func()) {
	defer conn.Close()
	appID, err := e.identify(e.ctx, hdr.Src.Addr(), hdr.Dst.Addr())
	if err != nil {
		release()
		slog.Warn("link: egress refused", "reason", err.Error(), "src", hdr.Src.Addr(), "dst", hdr.Dst.Addr())
		resetConn(conn)
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(egressHelloTimeout))
	hello, sni, err := ReadClientHello(conn)
	release()
	if err != nil {
		slog.Warn("link: egress refused, no TLS ClientHello with a server name", "app", appID)
		resetConn(conn)
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	d := Destination{Host: sni, Port: int(hdr.Dst.Port())}
	cell := e.traffic.cell(trafficKey{Service: appID, Dest: d.String()})
	// The bounds come before the database: an app at its bound must not
	// keep the shared pool busy with decisions it would be refused anyway.
	if !e.takeStream(appID) {
		cell.refused.Add(1)
		slog.Warn("link: egress refused", "app", appID, "dest", d.String(), "reason", ErrEgressBusy.Error())
		resetConn(conn)
		return
	}
	defer e.dropStream(appID)
	dctx, dcancel := context.WithTimeout(e.ctx, decisionTimeout)
	granted, selected, err := e.store.egressDecision(dctx, appID, d)
	dcancel()
	if err != nil {
		cell.refused.Add(1)
		slog.Error("link: egress: read the app's grant and selection failed", "app", appID, "err", err)
		resetConn(conn)
		return
	}
	client := e.svc.client
	f := egressFacts{session: e.svc.Role() == RoleClient, granted: granted, selected: selected, relay: client.relayAllows(d)}
	if f.session {
		f.session = client.Status().State == StateConnected
	}
	if err := decideEgress(f); err != nil {
		cell.refused.Add(1)
		slog.Warn("link: egress refused", "app", appID, "dest", d.String(), "reason", err.Error())
		resetConn(conn)
		return
	}
	octx, cancel := context.WithTimeout(e.ctx, HeaderTimeout)
	st, closed, err := client.OpenEgress(octx, d, appID)
	cancel()
	if err != nil {
		cell.refused.Add(1)
		slog.Warn("link: egress refused, no stream through the link", "app", appID, "dest", d.String(), "category", category(err))
		resetConn(conn)
		return
	}
	if _, err := st.Write(hello); err != nil {
		cell.refused.Add(1)
		_ = st.Close()
		resetConn(conn)
		return
	}
	cell.up.Add(int64(len(hello)))
	cell.conns.Add(1)
	splice(conn, st, &cell.up, &cell.down, closed)
}

// resetConn closes c with a TCP reset where it can: a refused connection
// ends at once, and the app sees it fail rather than hang.
func resetConn(c net.Conn) {
	raw := c
	if tc, ok := c.(*tls.Conn); ok {
		raw = tc.NetConn()
	}
	if tcp, ok := raw.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = raw.Close()
	_ = c.Close()
}

// Routes are the destinations the sidecar routes to Krill: every saved
// destination of an app in a granted organization, while the installation is
// a client. Anything else gets no route (the link's state, not the apps').
func (e *Egress) Routes(ctx context.Context) ([]Destination, error) {
	if e.svc.Role() != RoleClient {
		return nil, nil
	}
	apps, err := e.store.egressApps(ctx)
	if err != nil {
		return nil, err
	}
	var out []Destination
	for _, a := range apps {
		if a.Granted {
			out = append(out, a.Saved...)
		}
	}
	return SortDestinations(out), nil
}

// DynamicConfig is the sidecar's dynamic configuration (EgressDynamicConfig
// over Routes), empty while there is nothing to route.
func (e *Egress) DynamicConfig(ctx context.Context) (map[string]any, error) {
	routes, err := e.Routes(ctx)
	if err != nil {
		return nil, err
	}
	if len(routes) == 0 {
		return map[string]any{}, nil
	}
	local, err := e.store.Local(ctx)
	if errors.Is(err, errMissing) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the sidecar's certificates: %w", err)
	}
	if e.upErr != nil {
		return nil, e.upErr
	}
	return EgressDynamicConfig(routes, e.upstream, local), nil
}

// publishManifest sends the relay the client's services: every app of a
// granted organization with a saved selection. Publications are serialized,
// so an older reading never replaces a newer one.
func (e *Egress) publishManifest(ctx context.Context) {
	if e.svc.Role() != RoleClient {
		return
	}
	e.manifestMu.Lock()
	defer e.manifestMu.Unlock()
	apps, err := e.store.egressApps(ctx)
	if err != nil {
		slog.Warn("link: build the manifest failed", "err", err)
		return
	}
	e.svc.client.SetManifest(manifestOf(apps))
}

// manifestOf lists the apps of granted organizations, by id.
func manifestOf(apps map[int64]*EgressApp) []ManifestService {
	var out []ManifestService
	for _, a := range apps {
		if !a.Granted || len(a.Saved) == 0 {
			continue
		}
		m := ManifestService{ID: a.ID, Path: a.Path}
		for _, d := range a.Saved {
			m.Destinations = append(m.Destinations, d.String())
		}
		out = append(out, m)
	}
	sortManifest(out)
	return out
}
