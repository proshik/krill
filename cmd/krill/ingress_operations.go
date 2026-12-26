package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/config"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/traefik"
)

const gatewayLockPath = "/run/krill-ingress-gateway.lock"

func privateIngressFile(path string, flags int) (*os.File, error) {
	fd, err := unix.Open(path, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, errors.New("invalid private ingress file")
	}
	return f, nil
}

func ingressFileLock(path string) (*os.File, error) {
	f, err := privateIngressFile(path, unix.O_CREAT|unix.O_RDWR)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

var errGatewayWriterBusy = errors.New("gateway writer lock timed out")

// The Swarm epoch label does not exist yet between Prepared and Apply. A queued
// stock writer must also see the durable hold if the initiating process died.
func gatewayWriterLock(ctx context.Context, path, dir string) (*os.File, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, errors.Join(errGatewayWriterBusy, err)
			}
			return nil, err
		}
		f, err := ingressFileLock(path)
		if errors.Is(err, unix.EWOULDBLOCK) {
			select {
			case <-ctx.Done():
			case <-time.After(40 * time.Millisecond):
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		status := traefik.ReadInstalledIngressDiagnostic(dir)
		if ctx.Err() != nil {
			f.Close()
			continue
		}
		if status.Block != "gateway_not_owned" {
			f.Close()
			return nil, errors.New("stock gateway writer fenced")
		}
		return f, nil
	}
}

// Docker can finish ServiceUpdate after the caller has died and lost its flock.
// A successful later ServiceDeploy advances the Swarm version (or creates a new
// service ID), so an outstanding request can no longer commit against that ID/version.
type stockGatewayEngine struct {
	docker.Engine
	dir string
}

func checkStockWrite(dir string) error {
	if _, err := os.Lstat(dir + ".stock-pending"); !errors.Is(err, os.ErrNotExist) {
		return errors.New("stock gateway update unacknowledged; reconcile before starting ingress")
	}
	return nil
}

func gatewayStartLock(ctx context.Context, path, dir string) (*os.File, error) {
	lock, err := gatewayWriterLock(ctx, path, dir)
	if err != nil {
		return nil, err
	}
	if err := checkStockWrite(dir); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func (e stockGatewayEngine) ServiceLabels(ctx context.Context, name string) (map[string]string, bool, error) {
	if err := checkStockWrite(e.dir); err != nil {
		// A matching label is not a write acknowledgement. Force reconciliation.
		return nil, false, err
	}
	return e.Engine.ServiceLabels(ctx, name)
}

func (e stockGatewayEngine) ServiceDeploy(ctx context.Context, spec docker.ServiceSpec) error {
	parent := filepath.Dir(e.dir)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(parent)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errOperationStorage
	}
	path := e.dir + ".stock-pending"
	f, err := privateIngressFile(path, unix.O_CREAT|unix.O_WRONLY)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close(), syncOperationDir(parent), syncOperationDir(filepath.Dir(parent))); err != nil {
		return err
	}
	if err := e.Engine.ServiceDeploy(ctx, spec); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncOperationDir(parent)
}

func reconcileStockGateway(ctx context.Context, engine docker.Engine, network string, nets []string, acme traefik.AcmeConfig, provider traefik.PanelProvider) error {
	if inIngressUnit(ingressUnit) {
		f, err := gatewayWriterLock(ctx, gatewayLockPath, ingressStateDir)
		if err != nil {
			return err
		}
		defer f.Close()
		if ingressUsesLocalDocker(os.Getenv("KRILL_DOCKER_HOST")) {
			engine = stockGatewayEngine{Engine: engine, dir: ingressStateDir}
		}
	}
	return traefik.Reconcile(ctx, engine, network, nets, acme, provider)
}

func newIngressID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

type actionRecord struct {
	State, Reason          string
	Dispatch, Invocation   string
	TokenID, UserID, OrgID int64
	At, Expires            time.Time
	Attempt                int
}

func (a actionRecord) claimable(dispatch, invocation string) bool {
	return dispatch != "" && a.Dispatch == dispatch && a.State == "submitted" && invocation != "" && a.Invocation == invocation && time.Now().Before(a.Expires)
}

func newAction(id api.Identity) actionRecord {
	return actionRecord{At: time.Now().UTC(), TokenID: id.TokenID, UserID: id.UserID, OrgID: id.OrgID}
}

type ingressOperation struct {
	ID, RequestID, Previous, Host, Binding, Epoch string
	Prepare, Start, Confirm                       actionRecord
	Returns                                       []actionRecord
	Deadline                                      time.Time
	Task, Generation, DirectTLS                   string
	Released                                      bool
}

func (op *ingressOperation) lastReturn() *actionRecord {
	if len(op.Returns) == 0 {
		return nil
	}
	return &op.Returns[len(op.Returns)-1]
}

type operationBook struct {
	Version int
	Entries []*ingressOperation
}

func (b operationBook) current() *ingressOperation {
	if len(b.Entries) == 0 {
		return nil
	}
	return b.Entries[len(b.Entries)-1]
}

func (b operationBook) head() string {
	if op := b.current(); op != nil {
		return op.ID
	}
	return "none"
}

type operationStore struct{ dir, identity, v2, legacy string }

const operationLimit = 1 << 20

var errOperationStorage = errors.New("cannot verify installed ingress operations")

func (s operationStore) load() (operationBook, error) {
	var b operationBook
	f, err := privateIngressFile(filepath.Join(s.dir, "operations"), unix.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return operationBook{Version: 1}, nil
	}
	if err != nil {
		return b, errOperationStorage
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, operationLimit+1))
	if err != nil || len(raw) > operationLimit {
		return b, errOperationStorage
	}
	if s.identity == "" {
		return b, errOperationStorage
	}
	plain, err := secret.Open(string(raw), s.identity)
	if err != nil && s.v2 != "" {
		plain, err = secret.Open(string(raw), s.v2)
	}
	if err != nil && s.legacy != "" {
		plain, err = secret.Open(string(raw), s.legacy)
	}
	if err != nil || json.Unmarshal([]byte(plain), &b) != nil || b.Version != 1 || len(b.Entries) == 0 || len(b.Entries) > 17 {
		return operationBook{}, errOperationStorage
	}
	for _, op := range b.Entries {
		if op == nil || op.ID == "" {
			return operationBook{}, errOperationStorage
		}
	}
	return b, nil
}

func syncOperationDir(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func checkIngressGrantRevocation() error {
	// Link already holds the settings row. Never wait for an operator who
	// could be draining that row or waiting for the HTTP service to stop.
	lock, err := (operationStore{dir: ingressStateDir}).lock()
	if err != nil {
		return api.Conflict("ingress operator busy")
	}
	defer lock.Close()
	if traefik.ReadInstalledIngressDiagnostic(ingressStateDir).Block != "gateway_not_owned" {
		return api.Conflict("ingress gateway held")
	}
	return nil
}

func (s operationStore) lock() (*os.File, error) {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return nil, err
	}
	for _, dir := range []string{s.dir, filepath.Dir(s.dir)} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0022 != 0 || dir == s.dir && info.Mode().Perm() != 0700 {
			return nil, errOperationStorage
		}
		if err := syncOperationDir(filepath.Dir(dir)); err != nil {
			return nil, err
		}
	}
	return ingressFileLock(filepath.Join(s.dir, "operator.lock"))
}

func (s operationStore) save(b operationBook) error {
	if s.identity == "" {
		return errOperationStorage
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	sealed, err := secret.Seal(string(raw), s.identity)
	if err != nil || len(sealed) > operationLimit {
		return errOperationStorage
	}
	f, err := os.CreateTemp(s.dir, ".operations-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(sealed)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(s.dir, "operations")); err != nil {
		return err
	}
	return syncOperationDir(s.dir)
}

// A local trial replaces the only authenticated proof of the previous release.
// Call under operator.lock, before allowing that replacement.
func (s operationStore) rememberRelease(ctx context.Context, cfg config.Config, v traefik.InstalledIngressView) error {
	if !v.Released || v.Phase != traefik.InstalledIngressReturned || v.Plan.OperationID == "" {
		return errOperationStorage
	}
	b, err := s.loadForTrial(ctx, cfg, v)
	if err != nil || b.current() == nil {
		return errOperationStorage
	}
	if err := b.current().reconcile(v); err != nil {
		return err
	}
	return s.save(b)
}

func (s operationStore) returnHeld(id, epoch string) bool {
	b, err := s.load()
	op := b.current()
	return err != nil || op == nil || op.ID != id || op.Epoch != epoch || op.lastReturn() != nil
}
