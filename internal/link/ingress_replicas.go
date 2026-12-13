package link

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/orgnet"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/traefik"
)

const (
	ingressReplicaPoll  = time.Second
	ingressReplicaFresh = 4 * time.Second
	ingressReplicaIO    = 3 * time.Second
)

// IngressReplicaOwner is an explicit one-host candidate owner, not startup wiring.
// Run owns worker I/O. The deploy hooks and publisher only touch in-memory state.
type IngressReplicaOwner struct {
	prep      *IngressReplicaPreparation
	worker    *docker.IngressWorker
	authority *IngressHelperAuthority
	publisher *traefik.IngressSnapshotPublisher
	image     string
	wake      chan struct{}

	mu      sync.Mutex
	apps    map[int64]*ingressReplicaApp
	retired []*ownedIngressReplica
}

type ingressReplicaApp struct {
	org               int64
	phase             uint64
	applying, stopped bool
	replicas          map[docker.IngressTask]*ownedIngressReplica
	endpoints         []IngressHelperEndpoint
	until             time.Time
}

type ownedIngressReplica struct {
	binding docker.IngressTask
	ctx     context.Context
	cancel  context.CancelFunc
	helper  *IngressHelper
}

func NewIngressReplicaOwner(prep *IngressReplicaPreparation, worker *docker.IngressWorker, authority *IngressHelperAuthority,
	publisher *traefik.IngressSnapshotPublisher, image string) (*IngressReplicaOwner, error) {
	if prep == nil || worker == nil || authority == nil || publisher == nil || !strings.HasPrefix(image, "sha256:") {
		return nil, errors.New("incomplete ingress replica assembly")
	}
	return &IngressReplicaOwner{prep: prep, worker: worker, authority: authority, publisher: publisher, image: image,
		wake: make(chan struct{}, 1), apps: make(map[int64]*ingressReplicaApp)}, nil
}

func (o *IngressReplicaOwner) Publisher() *traefik.IngressSnapshotPublisher { return o.publisher }

// The preparation key is scoped to the installation, not the helper epoch.
type IngressReplicaPreparation struct {
	store *Store
	host  string
	key   string
}

func NewIngressReplicaPreparation(store *Store, host, cluster, manager string) (*IngressReplicaPreparation, error) {
	if store == nil || !validIngressHost(host) || cluster == "" || manager == "" || !secret.Enabled() {
		return nil, errors.New("ingress replica preparation requires a canonical host, verified manager identity and encryption key")
	}
	key := secret.Fingerprint("krill ingress replica revisions v1", []byte(host+"\x00"+cluster+"\x00"+manager))
	return &IngressReplicaPreparation{store: store, host: host, key: key}, nil
}

type IngressTaskPreparation func(ctx context.Context, org, app, deploy int64, port int32, spec docker.ServiceSpec) (map[string]string, error)

func (p *IngressReplicaPreparation) Prepare(ctx context.Context) (IngressTaskPreparation, error) {
	return p.prepare(ctx, p.store.pool)
}

func (p *IngressReplicaPreparation) PrepareInTransaction(ctx context.Context, tx pgx.Tx) (IngressTaskPreparation, error) {
	return p.prepare(ctx, tx)
}

func (p *IngressReplicaPreparation) prepare(ctx context.Context, q db.DBTX) (IngressTaskPreparation, error) {
	orgID, appID, err := ingressPreparationApp(ctx, q, p.host)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, org, app, deploy int64, port int32, spec docker.ServiceSpec) (map[string]string, error) {
		if org != orgID || app != appID {
			return nil, nil
		}
		currentOrg, currentApp, err := ingressPreparationApp(ctx, q, p.host)
		if err != nil {
			return nil, err
		}
		if currentOrg != org || currentApp != app {
			return nil, errors.New("the ingress preparation target has changed")
		}
		if spec.Global || spec.Network != orgnet.Name(org) || port < 1 || port > 65535 || port == docker.IngressHelperPort {
			return nil, errors.New("ingress preparation requires a replicated service on its org overlay with a supported applied port")
		}
		return docker.IngressTaskLabels(org, app, uint16(port), p.revision(org, app, deploy, uint16(port), spec.Image)), nil
	}, nil
}

func (p *IngressReplicaPreparation) revision(org, app, deploy int64, port uint16, image string) string {
	mac := hmac.New(sha256.New, []byte(p.key))
	fmt.Fprintf(mac, "%d/%d/%d/%d\x00%s", org, app, deploy, port, image)
	return strconv.FormatInt(deploy, 10) + "-" + hex.EncodeToString(mac.Sum(nil))
}

func (p *IngressReplicaPreparation) OwnsRevision(b docker.IngressTask) bool {
	id, _, ok := strings.Cut(b.Revision, "-")
	deployID, err := strconv.ParseInt(id, 10, 64)
	return ok && err == nil && deployID > 0 && hmac.Equal([]byte(b.Revision), []byte(p.revision(b.OrgID, b.AppID, deployID, b.Port, b.Image)))
}

func (p *IngressReplicaPreparation) AuthorizeReplica(ctx context.Context, b docker.IngressTask) error {
	if b.Network != orgnet.Name(b.OrgID) || !p.OwnsRevision(b) {
		return errHelperDenied
	}
	scope, err := p.store.clientIngressScope(ctx, p.host)
	if err != nil || scope[b.AppID] != b.OrgID {
		return errors.Join(errHelperDenied, err)
	}
	return nil
}

func (o *IngressReplicaOwner) signal() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

func (o *IngressReplicaOwner) BeginIngressApply(ctx context.Context, org, app, deployID int64, port int32, network, image string) (map[string]string, func(bool), error) {
	scope, err := o.prep.store.clientIngressScope(ctx, o.prep.host)
	if err != nil {
		return nil, nil, err
	}
	enabled := org > 0 && scope[app] == org
	if enabled && (network != orgnet.Name(org) || port < 1 || port > 65535 || port == docker.IngressHelperPort || deployID <= 0) {
		return nil, nil, errors.New("candidate app requires its org overlay and a supported applied port")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	a := o.apps[app]
	if a == nil {
		if !enabled {
			return nil, nil, nil
		}
		a = &ingressReplicaApp{org: org}
		o.apps[app] = a
	}
	if a.org != org {
		return nil, nil, errHelperDenied
	}
	o.fenceLocked(a)
	a.applying, a.stopped = true, false
	phase := a.phase
	var labels map[string]string
	if enabled {
		labels = docker.IngressTaskLabels(org, app, uint16(port), o.prep.revision(org, app, deployID, uint16(port), image))
	}
	return labels, func(_ bool) {
		// Even an ambiguous apply must be resolved by the observed running task.
		o.mu.Lock()
		if a.phase == phase {
			a.applying = false
		}
		o.mu.Unlock()
		o.signal()
	}, nil
}

func (o *IngressReplicaOwner) IngressStop(appID int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if a := o.apps[appID]; a != nil {
		o.fenceLocked(a)
		a.applying, a.stopped = false, true
	}
}

func (o *IngressReplicaOwner) fenceLocked(a *ingressReplicaApp) {
	a.phase++
	for _, replica := range a.replicas {
		replica.cancel()
		o.retired = append(o.retired, replica)
	}
	clear(a.replicas)
	a.endpoints, a.until = nil, time.Time{}
	o.publisher.Invalidate()
	o.signal()
}

func (o *IngressReplicaOwner) Endpoints(orgID, appID int64) ([]IngressHelperEndpoint, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	a := o.apps[appID]
	if a == nil || a.org != orgID || !time.Now().Before(a.until) {
		return nil, errHelperDenied
	}
	return slices.Clone(a.endpoints), nil
}

func (o *IngressReplicaOwner) publish(app int64, phase uint64, endpoints []IngressHelperEndpoint, until time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	a := o.apps[app]
	if a == nil || a.phase != phase || a.applying || (a.stopped && len(endpoints) != 0) {
		return
	}
	o.setReadyLocked(a, endpoints, until)
}

func (o *IngressReplicaOwner) setReadyLocked(a *ingressReplicaApp, endpoints []IngressHelperEndpoint, until time.Time) {
	if a.until.IsZero() != until.IsZero() || !slices.Equal(a.endpoints, endpoints) {
		o.publisher.Invalidate()
	}
	a.endpoints, a.until = endpoints, until
}

func (o *IngressReplicaOwner) Run(ctx context.Context) {
	tick := time.NewTicker(ingressReplicaPoll)
	defer tick.Stop()
	defer o.shutdown()
	for ctx.Err() == nil {
		o.drainRetired(ctx)
		if err := o.reconcile(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("ingress replica snapshot unready", "err", err)
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		case <-o.wake:
		}
	}
}

func (o *IngressReplicaOwner) reconcile(ctx context.Context) error {
	probe, cancel := context.WithTimeout(ctx, ingressReplicaIO)
	scope, err := o.prep.store.clientIngressScope(probe, o.prep.host)
	cancel()
	o.mu.Lock()
	for id, a := range o.apps {
		if err != nil {
			o.setReadyLocked(a, nil, time.Time{})
		} else if scope[id] != a.org && (len(a.replicas) != 0 || !a.until.IsZero()) {
			o.fenceLocked(a)
			a.applying = false
		}
	}
	o.mu.Unlock()
	if err != nil {
		return err
	}
	var errs error
	for app, org := range scope {
		if err := o.reconcileApp(ctx, app, org); err != nil {
			errs = errors.Join(errs, fmt.Errorf("app %d: %w", app, err))
		}
	}
	return errs
}

func (o *IngressReplicaOwner) reconcileApp(ctx context.Context, app, org int64) error {
	o.mu.Lock()
	a := o.apps[app]
	if a == nil {
		a = &ingressReplicaApp{org: org}
		o.apps[app] = a
	}
	if a.org != org || a.applying {
		o.mu.Unlock()
		return nil
	}
	phase := a.phase
	o.mu.Unlock()
	probe, cancel := context.WithTimeout(ctx, ingressReplicaIO)
	bindings, err := o.worker.IngressReplicas(probe, org, app, orgnet.Name(org))
	cancel()
	if err != nil || slices.ContainsFunc(bindings, func(b docker.IngressTask) bool { return !o.prep.OwnsRevision(b) }) {
		o.publish(app, phase, nil, time.Time{})
		return errors.Join(errHelperDenied, err)
	}

	o.mu.Lock()
	if a.phase != phase || (a.stopped && len(bindings) != 0) {
		o.mu.Unlock()
		return nil
	}
	a.stopped = false
	owned := make([]*ownedIngressReplica, 0, len(bindings))
	for b, e := range a.replicas {
		if !slices.Contains(bindings, b) {
			o.dropLocked(a, e)
		}
	}
	if a.replicas == nil {
		a.replicas = make(map[docker.IngressTask]*ownedIngressReplica)
	}
	for _, b := range bindings {
		e := a.replicas[b]
		if e == nil {
			if slices.ContainsFunc(o.retired, func(old *ownedIngressReplica) bool { return old.binding.ContainerID == b.ContainerID }) {
				continue
			}
			phaseCtx, cancel := context.WithCancel(ctx)
			e = &ownedIngressReplica{binding: b, ctx: phaseCtx, cancel: cancel}
			a.replicas[b] = e
			o.setReadyLocked(a, nil, time.Time{})
		}
		owned = append(owned, e)
	}
	o.mu.Unlock()

	until := time.Now().Add(ingressReplicaFresh)
	endpoints := make([]IngressHelperEndpoint, 0, len(bindings))
	var errs error
	for _, replica := range owned {
		ep, lease, err := o.refreshReplica(a, replica)
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		until = earliestIngressTime(until, lease.Add(-time.Second))
		endpoints = append(endpoints, ep)
	}
	if len(endpoints) != len(bindings) || !time.Now().Before(until) {
		o.publish(app, phase, nil, time.Time{})
		return errors.Join(errHelperDenied, errs)
	}
	slices.SortFunc(endpoints, func(a, b IngressHelperEndpoint) int { return strings.Compare(a.ServerName, b.ServerName) })
	o.publish(app, phase, endpoints, until)
	return nil
}

func earliestIngressTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func (o *IngressReplicaOwner) refreshReplica(a *ingressReplicaApp, e *ownedIngressReplica) (IngressHelperEndpoint, time.Time, error) {
	b := e.binding
	ctx, cancel := context.WithTimeout(e.ctx, ingressReplicaIO)
	defer cancel()
	var err error
	if e.helper == nil {
		e.helper, err = StartIngressHelper(ctx, o.worker, o.authority, IngressHelperStart{
			OrgID: b.OrgID, AppID: b.AppID, TaskID: b.TaskID, ImageID: o.image,
			Authorize: func(ctx context.Context, got docker.IngressTask) error {
				if got != b || e.ctx.Err() != nil {
					return errHelperDenied
				}
				scope, err := o.prep.store.clientIngressScope(ctx, o.prep.host)
				if err != nil || scope[b.AppID] != b.OrgID || e.ctx.Err() != nil {
					return errors.Join(errHelperDenied, err)
				}
				return nil
			},
		})
	} else {
		err = e.helper.Renew(ctx)
	}
	var ep IngressHelperEndpoint
	var deadline time.Time
	var live bool
	if e.helper != nil {
		ep, deadline, live = e.helper.LeaseEndpoint()
	}
	if !live {
		o.mu.Lock()
		if a.replicas[b] == e {
			o.dropLocked(a, e)
		}
		o.mu.Unlock()
	}
	if !live || err != nil {
		return IngressHelperEndpoint{}, time.Time{}, errors.Join(errHelperDenied, err)
	}
	return ep, deadline, nil
}

func (o *IngressReplicaOwner) dropLocked(a *ingressReplicaApp, e *ownedIngressReplica) {
	e.cancel()
	delete(a.replicas, e.binding)
	o.retired = append(o.retired, e)
	o.setReadyLocked(a, nil, time.Time{})
}

func (o *IngressReplicaOwner) drainRetired(ctx context.Context) {
	o.mu.Lock()
	work := o.retired
	o.retired = nil
	o.mu.Unlock()
	for _, e := range work {
		if e.helper == nil {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, ingressReplicaIO)
		err := e.helper.Retire(attempt)
		cancel()
		if err != nil {
			slog.Warn("ingress helper retirement unconfirmed", "helper", e.helper.ContainerID(), "task", e.binding.TaskID, "err", err)
			o.mu.Lock()
			o.retired = append(o.retired, e)
			o.mu.Unlock()
		}
	}
}

func (o *IngressReplicaOwner) shutdown() {
	o.mu.Lock()
	for _, app := range o.apps {
		o.fenceLocked(app)
	}
	o.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	o.drainRetired(ctx)
}
