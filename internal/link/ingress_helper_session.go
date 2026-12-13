package link

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"sync"
	"time"

	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/orgnet"
	"github.com/proshik/krill/internal/traefik"
)

type IngressHelperStart struct {
	OrgID, AppID int64
	TaskID       string
	ImageID      string
	Authorize    func(context.Context, docker.IngressTask) error
}

type IngressHelperEndpoint struct {
	Binding    docker.IngressTask
	Addr       netip.AddrPort
	ServerName string
	RootCA     string
}

func (e IngressHelperEndpoint) HTTPBackend(certFile, keyFile string) traefik.HTTPBackend {
	return traefik.HTTPBackend{ServiceID: e.Binding.ServiceID, NetworkID: e.Binding.NetworkID, Port: e.Binding.Port, IP: e.Addr.Addr(),
		TLS: &traefik.HTTPBackendTLS{Port: e.Addr.Port(), ServerName: e.ServerName, RootCA: e.RootCA, ClientCertFile: certFile, ClientKeyFile: keyFile}}
}

type ingressHelperControl interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
	ID() string
	Recheck(context.Context) error
	Remove(context.Context) error
	StopAndRemove(context.Context) error
}

// IngressHelper owns one deliberate candidate binding. It never discovers
// replacement tasks, restarts a process, or renews from cached observations.
type IngressHelper struct {
	mu        sync.Mutex
	binding   docker.IngressTask
	authority *IngressHelperAuthority
	authorize func(context.Context, docker.IngressTask) error
	attach    ingressHelperControl
	scan      *bufio.Scanner
	boot      string
	epoch     string
	csr       string
	issued    time.Time
	deadline  time.Time
	withdrawn bool
	quiescent bool
}

func StartIngressHelper(ctx context.Context, worker *docker.IngressWorker, authority *IngressHelperAuthority, spec IngressHelperStart) (_ *IngressHelper, retErr error) {
	if spec.Authorize == nil || authority == nil || worker == nil {
		return nil, errHelperDenied
	}
	b, err := worker.InspectTask(ctx, spec.OrgID, spec.AppID, orgnet.Name(spec.OrgID), spec.TaskID)
	if err != nil {
		return nil, err
	}
	if err := spec.Authorize(ctx, b); err != nil {
		return nil, err
	}
	epoch := newHelperEpoch()
	att, err := worker.Start(ctx, b, spec.ImageID, epoch)
	if err != nil {
		return nil, err
	}
	h := &IngressHelper{binding: b, authority: authority, authorize: spec.Authorize, attach: att, scan: helperScanner(att), epoch: epoch}
	defer func() {
		if retErr != nil {
			_ = att.Close()
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			retErr = errors.Join(retErr, att.Remove(cleanup))
		}
	}()
	if err = h.withControl(ctx, func() error {
		hello, err := readHelperMessage(h.scan)
		if err != nil || hello.Type != "hello" || !validHelperEpoch(hello.Boot) {
			return errors.New("ingress helper did not send a fresh boot identity")
		}
		h.boot = hello.Boot
		if err := h.attest(ctx); err != nil {
			return err
		}
		h.csr, h.issued = hello.CSR, time.Now()
		leaf, err := authority.issue(h.epoch, h.csr, h.issued)
		if err != nil {
			return err
		}
		return json.NewEncoder(att).Encode(helperMessage{Type: "init", Boot: h.boot, Epoch: h.epoch, IP: b.IP, Port: b.Port, Leaf: leaf, Gateway: authority.gateway})
	}); err != nil {
		return nil, fmt.Errorf("initialize exact ingress helper: %w", err)
	}
	if err := h.Renew(ctx); err != nil {
		return nil, fmt.Errorf("first ingress helper grant: %w", err)
	}
	return h, nil
}

func (h *IngressHelper) ContainerID() string { return h.attach.ID() }

func (h *IngressHelper) attest(ctx context.Context) error {
	if err := h.attach.Recheck(ctx); err != nil {
		return err
	}
	if err := h.authorize(ctx, h.binding); err != nil {
		return err
	}
	return ctx.Err()
}

func (h *IngressHelper) withControl(ctx context.Context, op func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(4 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := h.attach.SetDeadline(deadline); err != nil {
		return err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = h.attach.SetDeadline(time.Now()); close(done) })
	defer func() {
		if !stop() {
			<-done
		}
		_ = h.attach.SetDeadline(time.Time{})
	}()
	return op()
}

func (h *IngressHelper) exchange(m helperMessage, want string) (helperMessage, error) {
	m.Boot, m.Epoch = h.boot, h.epoch
	if err := json.NewEncoder(h.attach).Encode(m); err != nil {
		return helperMessage{}, err
	}
	reply, err := readHelperMessage(h.scan)
	if err != nil {
		return helperMessage{}, err
	}
	if reply.Type != want || reply.Boot != h.boot || reply.Epoch != h.epoch {
		return helperMessage{}, errHelperDenied
	}
	return reply, nil
}

func (h *IngressHelper) Renew(ctx context.Context) error {
	return h.renew(ctx, helperMessage{})
}

func (h *IngressHelper) RotateGateway(ctx context.Context, phase, leaf string, until time.Time) error {
	return h.renew(ctx, helperMessage{Rotation: phase, Gateway: leaf, Until: until.UnixNano()})
}

func (h *IngressHelper) renew(ctx context.Context, grant helperMessage) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.withdrawn || (!h.deadline.IsZero() && !time.Now().Before(h.deadline)) {
		return errHelperDenied
	}
	start := time.Now()
	var unverified bool
	err := h.withControl(ctx, func() error {
		challenge, err := h.exchange(helperMessage{Type: "challenge"}, "challenge")
		if err != nil || challenge.Ticket == "" {
			return errHelperDenied
		}
		if err := h.attest(ctx); err != nil {
			unverified = true
			return err
		}
		var leaf string
		if start.Sub(h.issued) >= ingressHelperLeafLifetime/2 {
			leaf, err = h.authority.issue(h.epoch, h.csr, start)
			if err != nil {
				return err
			}
		}
		grant.Type, grant.Ticket, grant.Leaf = "grant", challenge.Ticket, leaf
		ready, err := h.exchange(grant, "ready")
		if err != nil || ready.Ticket != challenge.Ticket {
			return errHelperDenied
		}
		if leaf != "" {
			h.issued = start
		}
		return nil
	})
	if err != nil {
		if !unverified {
			h.withdrawn = true
			_ = h.attach.Close()
		}
		return err
	}
	h.deadline = start.Add(ingressHelperLease)
	return nil
}

func (h *IngressHelper) Endpoint(ctx context.Context, org, app int64) (IngressHelperEndpoint, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ready := func() bool { return !h.withdrawn && time.Until(h.deadline) > time.Second }
	if org != h.binding.OrgID || app != h.binding.AppID || !ready() {
		return IngressHelperEndpoint{}, errHelperDenied
	}
	if err := h.attest(ctx); err != nil {
		h.withdrawn = true
		_ = h.attach.Close()
		return IngressHelperEndpoint{}, err
	}
	if err := h.withControl(ctx, func() error {
		_, err := h.exchange(helperMessage{Type: "status"}, "ready")
		return err
	}); err != nil {
		h.withdrawn = true
		return IngressHelperEndpoint{}, err
	}
	if !ready() {
		return IngressHelperEndpoint{}, errHelperDenied
	}
	return h.endpointLocked(), nil
}

func (h *IngressHelper) endpointLocked() IngressHelperEndpoint {
	return IngressHelperEndpoint{Binding: h.binding, Addr: netip.AddrPortFrom(h.binding.IP, docker.IngressHelperPort),
		ServerName: helperServerName(h.epoch), RootCA: h.authority.root}
}

func (h *IngressHelper) LeaseEndpoint() (IngressHelperEndpoint, time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.endpointLocked(), h.deadline, !h.withdrawn && time.Now().Before(h.deadline)
}

func (h *IngressHelper) Retire(ctx context.Context) error {
	ack, cancel := context.WithTimeout(ctx, time.Second)
	err := h.Revoke(ack)
	cancel()
	if err != nil {
		return h.attach.StopAndRemove(ctx)
	}
	return h.Cleanup(ctx)
}

func (h *IngressHelper) Revoke(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.withdrawn = true
	if h.quiescent {
		return nil
	}
	err := h.withControl(ctx, func() error {
		_, err := h.exchange(helperMessage{Type: "revoke"}, "retired")
		return err
	})
	h.quiescent = err == nil
	_ = h.attach.Close()
	return err
}

func (h *IngressHelper) Cleanup(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.quiescent {
		return errors.New("ingress helper quiescence not confirmed")
	}
	return h.attach.Remove(ctx)
}

func (h *IngressHelper) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.withdrawn = true
	return h.attach.Close()
}
