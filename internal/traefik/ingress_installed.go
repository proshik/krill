package traefik

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"embed"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"

	"github.com/proshik/krill/internal/docker"
	guard "github.com/proshik/krill/internal/traefik/ingressguard"
)

//go:embed ingressguard/guard.go ingressguard/.traefik.yml
var installedGuard embed.FS

const InstalledIngressProviderPath = "/_krill/gateway/ingress"
const InstalledIngressStateDir = "/var/lib/krill/ingress"

const (
	InstalledIngressPending   = ingressTrialPending
	InstalledIngressConfirmed = ingressTrialConfirmed
	InstalledIngressReturned  = ingressTrialReturned
)

type InstalledIngressApp struct {
	Binding             docker.IngressTask
	DomainID            int64
	ImageID, Address    string
	Binary, GatewayCert [32]byte
}

type InstalledIngressPlan struct {
	OperationID                          string `json:",omitempty"`
	StartDispatch                        string `json:",omitempty"`
	ManagementBinding                    string `json:",omitempty"`
	PendingTask                          string `json:",omitempty"`
	PendingGeneration                    string `json:",omitempty"`
	Baseline                             LegacyIngressGateway
	Host, LegacyURL, CandidateURL, Token string
	Graph, Leaf                          [32]byte
	App                                  *InstalledIngressApp  `json:",omitempty"`
	ACME                                 *InstalledIngressACME `json:",omitempty"`
}

type InstalledIngressACME struct {
	Directory, Roots string
	TestHours        int  `json:",omitempty"`
	LetsEncrypt      bool `json:",omitempty"`
}

func NewInstalledIngressACME(directory string, pemRoots []byte, hours int) (*InstalledIngressACME, error) {
	u, err := url.Parse(directory)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Path == "" {
		return nil, errors.New("installed ingress ACME needs an explicit private HTTPS directory")
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || !ip.Is4() || !ip.IsPrivate() || hours < 0 || hours >= 24 {
		return nil, errors.New("installed ingress ACME needs a private IPv4 CA and test duration below 24 hours")
	}
	bundle := strings.TrimSpace(string(pemRoots))
	if len(bundle) == 0 || len(bundle) > 64<<10 {
		return nil, errors.New("installed ingress ACME needs a PEM trust bundle")
	}
	var roots strings.Builder
	for rest := []byte(bundle); len(rest) != 0; {
		if !strings.HasPrefix(string(rest), "-----BEGIN CERTIFICATE-----") {
			return nil, errors.New("installed ingress ACME trust bundle must contain only CA certificates")
		}
		cert, next := pem.Decode(rest)
		if cert == nil || cert.Type != "CERTIFICATE" {
			return nil, errors.New("installed ingress ACME trust bundle must contain only CA certificates")
		}
		parsed, err := x509.ParseCertificate(cert.Bytes)
		if err != nil || !parsed.IsCA {
			return nil, errors.New("installed ingress ACME trust bundle must contain only CA certificates")
		}
		if err := pem.Encode(&roots, &pem.Block{Type: "CERTIFICATE", Bytes: parsed.Raw}); err != nil {
			return nil, errors.New("cannot encode ingress ACME trust bundle")
		}
		rest = []byte(strings.TrimSpace(string(next)))
	}
	return &InstalledIngressACME{Directory: directory, Roots: roots.String(), TestHours: hours}, nil
}

func (p *IngressPublisher) bindPublicACME(r *ingressTrialRecord) error {
	if r.Installed == nil || r.Installed.ACME == nil || !r.Installed.ACME.LetsEncrypt {
		return nil
	}
	_, mountpoint, ok := strings.Cut(r.Volume, "|")
	if !ok || !filepath.IsAbs(mountpoint) {
		return errors.New("invalid sealed ACME volume path")
	}
	p.acmeStore = filepath.Join(mountpoint, "acme-alpn-public.json")
	return nil
}

func matchPublicACMELeaf(path, host string, served []byte) error {
	mismatch := errors.New("gateway did not serve the selected host's public TLS-ALPN certificate")
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return mismatch
	}
	defer f.Close()
	const maxStore = 8 << 20
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > maxStore {
		return mismatch
	}
	var store map[string]struct {
		Certificates []struct {
			Domain      struct{ Main string }
			Certificate []byte
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxStore+1))
	if err != nil || len(data) > maxStore || json.Unmarshal(data, &store) != nil {
		return mismatch
	}
	for _, cert := range store["le-alpn"].Certificates {
		leaf, _ := pem.Decode(cert.Certificate)
		if cert.Domain.Main == host && leaf != nil && leaf.Type == "CERTIFICATE" && hmac.Equal(leaf.Bytes, served) {
			return nil
		}
	}
	return mismatch
}

func (p InstalledIngressPlan) CertificateRoots() (*x509.CertPool, error) {
	if p.ACME == nil {
		return nil, nil
	}
	if p.ACME.LetsEncrypt {
		if *p.ACME != (InstalledIngressACME{LetsEncrypt: true}) {
			return nil, errors.New("invalid installed ingress Let's Encrypt policy")
		}
		return nil, nil
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(p.ACME.Roots)) {
		return nil, errors.New("unknown installed ingress ACME trust bundle")
	}
	return roots, nil
}

func (a InstalledIngressACME) rootsName() string {
	return fmt.Sprintf("acme-roots-%x.pem", sha256.Sum256([]byte(a.Roots)))
}

func (a InstalledIngressACME) resolverArgs(email string) []string {
	const prefix = "--certificatesresolvers.le-alpn.acme."
	if a.LetsEncrypt {
		return []string{
			prefix + "caserver=https://acme-v02.api.letsencrypt.org/directory",
			prefix + "email=" + email,
			prefix + "storage=/letsencrypt/acme-alpn-public.json",
			prefix + "tlschallenge=true",
		}
	}
	args := []string{prefix + "caserver=" + a.Directory, prefix + "email=" + email,
		prefix + "storage=/letsencrypt/acme-alpn.json", prefix + "tlschallenge=true",
		prefix + "cacertificates=/plugins-local/" + a.rootsName()}
	if a.TestHours > 0 {
		args = append(args, fmt.Sprintf("%scertificatesduration=%d", prefix, a.TestHours))
	}
	return args
}

type InstalledIngressDeploy struct {
	Name, Phase, Repository, OldTag, Tag, Image string
	ID                                          int64
	Version                                     uint64
	Before, After, StandbySpec                  [32]byte
	StandbyID                                   string
	Standby, Canonical                          docker.IngressTask
	VolumeName, VolumeIdentity, OldImage        string
	PausedBefore, PausedAfter, Restored         [32]byte
	StepVersion                                 uint64
}

type InstalledGatewayRotation struct {
	Old, Next [32]byte
	Task      string
	Until     time.Time
	Committed bool
}

type installedIngressIntent struct {
	InstalledIngressPlan
	Key, Generation         string
	Released                bool
	Draining, Quiesced      bool
	Handoff                 string                    `json:",omitempty"`
	GatewayTask             string                    `json:",omitempty"`
	GatewayProofLost        bool                      `json:",omitempty"`
	GatewayAdmissionRunning bool                      `json:",omitempty"`
	Deploy                  *InstalledIngressDeploy   `json:",omitempty"`
	Rotation                *InstalledGatewayRotation `json:",omitempty"`
}

type InstalledIngressView struct {
	Epoch, Phase       string
	Due                time.Time
	Plan               InstalledIngressPlan
	Released, Draining bool
	Handoff            string
	Deploy             *InstalledIngressDeploy
	Rotation           *InstalledGatewayRotation
	key                string
	generation         string
}

func (v InstalledIngressView) GuardGraph(plain []byte) ([]byte, error) {
	if sha256.Sum256(plain) != v.Plan.Graph {
		return nil, errors.New("installed ingress graph differs from the legacy graph")
	}
	var graph map[string]any
	if err := json.Unmarshal(plain, &graph); err != nil {
		return nil, errors.New("invalid installed ingress graph")
	}
	http, ok := graph["http"].(map[string]any)
	if !ok {
		return nil, errors.New("installed ingress requires an HTTP graph")
	}
	routers, ok := http["routers"].(map[string]any)
	if !ok {
		return nil, errors.New("installed ingress requires HTTP routers")
	}
	for _, entry := range routers {
		router, ok := entry.(map[string]any)
		if !ok {
			return nil, errors.New("invalid installed ingress router")
		}
		if router["middlewares"] == nil {
			continue
		}
		items, ok := router["middlewares"].([]any)
		if !ok {
			return nil, errors.New("invalid installed ingress middleware list")
		}
		names := make([]string, 0, len(items))
		for _, item := range items {
			name, ok := item.(string)
			if !ok {
				return nil, errors.New("invalid installed ingress middleware name")
			}
			names = append(names, name)
		}
		router["middlewares"] = names
	}
	p := IngressPublisher{host: v.Plan.Host, key: v.key}
	if _, err := p.protect(graph, v.generation); err != nil {
		return nil, err
	}
	return json.Marshal(graph)
}

type InstalledIngressTrial struct {
	trial      *ingressGatewayTrial
	returnHeld func(operationID, epoch string) bool
	// Accessed under the journal transition lock.
	admittedEpoch, admittedGeneration, lostEpoch string
	targetMu                                     sync.Mutex
	diagnosticTarget                             atomic.Pointer[installedDiagnosticTarget]
}

func OpenInstalledIngressTrial(api *client.Client, dir string, create bool) (*InstalledIngressTrial, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("invalid installed ingress directory")
	}
	if create {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
		parent, err := os.Lstat(filepath.Dir(dir))
		if err != nil || !parent.IsDir() || parent.Mode().Perm()&0022 != 0 || !ingressOwned(parent) {
			return nil, errors.New("installed ingress state parent is not private to the operator")
		}
		if err := syncIngressDir(filepath.Dir(dir)); err != nil {
			return nil, err
		}
		if err := syncIngressDir(filepath.Dir(filepath.Dir(dir))); err != nil {
			return nil, err
		}
	}
	if err := checkInstalledIngressDir(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "key")
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) && create {
		if _, err := os.Lstat(filepath.Join(dir, "trial")); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("installed ingress journal key is unavailable")
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err == nil {
			var key [32]byte
			rand.Read(key[:])
			_, err := f.Write(key[:])
			if err := errors.Join(err, f.Sync(), f.Close(), syncIngressDir(dir)); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	key, err := readInstalledIngressKey(path)
	if err != nil {
		return nil, err
	}
	g, err := openIngressGatewayTrial(api, dir, key)
	if err != nil {
		return nil, err
	}
	return &InstalledIngressTrial{trial: g}, nil
}

func checkInstalledIngressDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 || !ingressOwned(info) {
		return errors.New("installed ingress needs a private root-owned directory")
	}
	return nil
}

func readInstalledIngressKey(path string) (key [32]byte, err error) {
	f, info, err := openIngressRegular(path)
	if err != nil {
		return key, err
	}
	if info.Mode().Perm() != 0600 || !ingressOwned(info) || info.Size() != int64(len(key)) {
		_ = f.Close()
		return key, errors.New("cannot verify the installed ingress journal key")
	}
	_, err = io.ReadFull(f, key[:])
	return key, errors.Join(err, f.Close())
}

func ingressOwned(info os.FileInfo) bool {
	return info.Sys().(*syscall.Stat_t).Uid == uint32(os.Geteuid())
}

func syncIngressDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func (t *InstalledIngressTrial) LockOperator() (*os.File, error) {
	return t.trial.lock("operator.lock")
}

func installedView(r *ingressTrialRecord) (InstalledIngressView, error) {
	if r.Epoch == "" {
		return InstalledIngressView{}, nil
	}
	i := r.Installed
	if i == nil || i.Key == "" || i.Generation == "" || (i.Released && r.Phase != ingressTrialReturned) {
		return InstalledIngressView{}, errors.New("unknown installed ingress intent")
	}
	if i.Quiesced && !i.Draining || i.App == nil && (i.Draining || i.Quiesced || r.Phase == ingressTrialConfirmed) {
		return InstalledIngressView{}, errTrialPhase
	}
	switch r.Phase {
	case ingressTrialPrepared, ingressTrialArmed, ingressTrialPending, ingressTrialConfirmed, ingressTrialReturning, ingressTrialReturned:
	default:
		return InstalledIngressView{}, errTrialPhase
	}
	if i.Deploy != nil && (i.App == nil || i.Handoff == "" || i.Deploy.Name != i.Handoff || i.Deploy.ID <= 0 || r.Phase != ingressTrialConfirmed) {
		return InstalledIngressView{}, errors.New("unknown installed ingress deploy intent")
	}
	if rot := i.Rotation; rot != nil {
		if i.App == nil || r.Phase != ingressTrialConfirmed || i.Draining || i.Handoff != "" || rot.Task == "" || rot.Old == ([32]byte{}) || rot.Next == ([32]byte{}) || rot.Old == rot.Next || rot.Until.IsZero() || i.App.GatewayCert != rot.canonical() {
			return InstalledIngressView{}, errors.New("unknown installed ingress gateway rotation")
		}
	}
	return InstalledIngressView{Epoch: r.Epoch, Phase: r.Phase, Due: r.Deadline, Plan: i.InstalledIngressPlan,
		Released: i.Released, Draining: i.Draining, Handoff: i.Handoff, Deploy: i.Deploy, Rotation: i.Rotation, key: i.Key, generation: i.Generation}, nil
}

func (t *InstalledIngressTrial) View(ctx context.Context) (v InstalledIngressView, err error) {
	err = t.trial.txn(ctx, func(_ context.Context, r *ingressTrialRecord) (err error) {
		v, err = installedView(r)
		return err
	})
	return
}

func (t *InstalledIngressTrial) Prepare(ctx context.Context, plan InstalledIngressPlan, window time.Duration) (string, error) {
	p, err := NewIngressPublisher(plan.Host)
	if err != nil {
		return "", err
	}
	pluginDir := filepath.Join(t.trial.dir, "plugins")
	dir := filepath.Join(pluginDir, "src", "krillingressguard")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	for _, name := range []string{"guard.go", ".traefik.yml"} {
		data, err := installedGuard.ReadFile("ingressguard/" + name)
		if err != nil {
			return "", err
		}
		if err := writeIngressPluginFile(filepath.Join(dir, name), data); err != nil {
			return "", err
		}
	}
	if plan.ACME != nil {
		if plan.App == nil || plan.Leaf != [32]byte{} {
			return "", errors.New("installed ingress ACME requires the unpinned fixed app route")
		}
		if plan.ACME.LetsEncrypt {
			if _, err := plan.CertificateRoots(); err != nil {
				return "", err
			}
		} else {
			checked, err := NewInstalledIngressACME(plan.ACME.Directory, []byte(plan.ACME.Roots), plan.ACME.TestHours)
			if err != nil || *checked != *plan.ACME {
				return "", errors.New("invalid installed ingress ACME policy")
			}
			if err := writeIngressPluginFile(filepath.Join(pluginDir, plan.ACME.rootsName()), []byte(plan.ACME.Roots)); err != nil {
				return "", err
			}
		}
	}
	for _, dir := range []string{dir, filepath.Dir(dir), pluginDir, t.trial.dir} {
		if err := syncIngressDir(dir); err != nil {
			return "", err
		}
	}
	address := "127.0.0.1:443"
	if plan.App != nil {
		address = plan.App.Address
	}
	return t.trial.prepareWithIntent(ctx, address, pluginDir, plan.CandidateURL, window,
		&installedIngressIntent{InstalledIngressPlan: plan, Key: p.key, Generation: rand.Text()})
}

func writeIngressPluginFile(path string, data []byte) error {
	current, err := os.ReadFile(path)
	if err == nil && string(current) == string(data) {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return errors.New("installed ingress plugin files differ from the sealed inputs")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}

func (t *InstalledIngressTrial) Apply(ctx context.Context, epoch string, preflight func(context.Context) error) error {
	return t.trial.apply(ctx, epoch, preflight)
}

func (t *InstalledIngressTrial) Armed(ctx context.Context, epoch string) error {
	return t.trial.txn(ctx, func(_ context.Context, r *ingressTrialRecord) error {
		if r.Epoch != epoch || r.Phase != ingressTrialArmed || r.Installed == nil {
			return errTrialUnarmed
		}
		return t.trial.checkActor(epoch)
	})
}

func (t *InstalledIngressTrial) Witness(ctx context.Context, epoch string) (task string, err error) {
	err = t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		v, err := installedView(r)
		if err != nil || v.Epoch != epoch || v.Phase != ingressTrialPending || !time.Now().Before(v.Due) {
			return errTrialPhase
		}
		if err := t.trial.checkActor(epoch); err != nil {
			return err
		}
		before, err := t.trial.candidate(ctx, r)
		if err != nil {
			return err
		}
		p := IngressPublisher{host: v.Plan.Host, key: v.key}
		gen, err := p.probe(ctx, r.Address, nil)
		if err != nil || gen != v.generation {
			return errors.New("installed ingress gateway has not proven its generation")
		}
		after, err := t.trial.candidate(ctx, r)
		if err != nil || before != after || !time.Now().Before(v.Due) {
			return errTrialChanged
		}
		task = after
		return nil
	})
	return
}

func (t *InstalledIngressTrial) AppPublisher(v InstalledIngressView, cert, key string) *IngressSnapshotPublisher {
	p := &IngressSnapshotPublisher{guard: &IngressPublisher{host: v.Plan.Host, key: v.key, fixed: guard.Config{
		RouteDir: filepath.Join("/plugins-local", "routes-"+v.Epoch), CertFile: cert, KeyFile: key,
	}}, preinstalledLeaf: v.Plan.ACME == nil}
	if v.Plan.ACME != nil && v.Phase != ingressTrialConfirmed {
		p.initialACMEReady = func(ctx context.Context) bool {
			_, err := t.ValidateAppACME(ctx, v.Epoch, v.Plan.App.Address, v.Plan.Host)
			return err == nil
		}
	}
	return p
}

func (r InstalledGatewayRotation) canonical() [32]byte {
	if r.Committed {
		return r.Next
	}
	return r.Old
}

func (t *InstalledIngressTrial) BeginGatewayRotation(ctx context.Context, v InstalledIngressView, next [32]byte, until time.Time) error {
	return t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		i := r.Installed
		if !sameRotationBinding(r, v) || t.returnFenced(r) || i.Rotation != nil || next == ([32]byte{}) || next == i.App.GatewayCert || !time.Now().Before(until) {
			return errTrialPhase
		}
		task, err := t.appGatewayTask(ctx, r)
		if err != nil {
			return err
		}
		i.Rotation = &InstalledGatewayRotation{Old: i.App.GatewayCert, Next: next, Task: task, Until: until}
		return t.trial.save(r)
	})
}

func sameRotationBinding(r *ingressTrialRecord, v InstalledIngressView) bool {
	i := r.Installed
	return r.Epoch == v.Epoch && r.Phase == ingressTrialConfirmed && i != nil && i.App != nil && v.Plan.App != nil && !i.Draining && !i.Released && i.Handoff == "" && i.Deploy == nil && *i.App == *v.Plan.App
}

func (t *InstalledIngressTrial) advanceGatewayRotation(ctx context.Context, v InstalledIngressView, commit bool) error {
	return t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		i := r.Installed
		if !sameRotationBinding(r, v) || v.Rotation == nil || i.Rotation == nil || *i.Rotation != *v.Rotation {
			return errTrialPhase
		}
		if commit {
			if err := t.checkAppAdmission(r); err != nil {
				return err
			}
			task, err := t.appGatewayTask(ctx, r)
			if err != nil || task != i.Rotation.Task || i.Rotation.Committed || !time.Now().Before(i.Rotation.Until) {
				return errTrialChanged
			}
			i.App.GatewayCert = i.Rotation.Next
			i.Rotation.Committed = true
		} else {
			i.Rotation = nil
		}
		return t.trial.save(r)
	})
}

func (t *InstalledIngressTrial) CommitGatewayRotation(ctx context.Context, v InstalledIngressView) error {
	return t.advanceGatewayRotation(ctx, v, true)
}

func (t *InstalledIngressTrial) FinishGatewayRotation(ctx context.Context, v InstalledIngressView) error {
	return t.advanceGatewayRotation(ctx, v, false)
}

func (t *InstalledIngressTrial) WriteAppTarget(v InstalledIngressView, slot string, backend HTTPBackend, until time.Time, credential [32]byte) error {
	if v.Plan.App == nil || (slot != "active" && slot != "candidate") || backend.TLS == nil || !backend.IP.Is4() || !backend.IP.IsPrivate() {
		return errors.New("invalid target for installed ingress")
	}
	b := backend.TLS
	target := guard.Target{Addr: netip.AddrPortFrom(backend.IP, b.Port).String(), Name: b.ServerName, CA: b.RootCA,
		Until: min(until.UnixNano(), time.Now().Add(guard.RouteLifetime).UnixNano()), Credential: fmt.Sprintf("%x", credential)}
	target.Seal = target.Signature(v.key, v.Plan.Host, slot)
	data, err := json.Marshal(target)
	if err != nil {
		return err
	}
	dir := filepath.Join(t.trial.dir, "plugins", "routes-"+v.Epoch)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".route-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err := errors.Join(err, file.Close()); err != nil {
		return err
	}
	path := filepath.Join(dir, slot+".json")
	if slot != "active" {
		return os.Rename(file.Name(), path)
	}
	t.targetMu.Lock()
	defer t.targetMu.Unlock()
	identity := target
	identity.Seal, identity.Until = "", 0
	previous := t.diagnosticTarget.Load()
	same := previous != nil && previous.epoch == v.Epoch && previous.identity == identity
	until = time.Unix(0, target.Until)
	if !same || until.Before(previous.until) {
		t.diagnosticTarget.Store(nil)
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	published := time.Now()
	if same && published.Before(previous.until) {
		published = previous.published
	}
	t.diagnosticTarget.Store(&installedDiagnosticTarget{epoch: v.Epoch, identity: identity, published: published, until: until})
	return nil
}

func (t *InstalledIngressTrial) CloseAppTarget(v InstalledIngressView) error {
	if v.Plan.App == nil || v.Epoch == "" {
		return errTrialPhase
	}
	dir := filepath.Join(t.trial.dir, "plugins", "routes-"+v.Epoch)
	t.targetMu.Lock()
	defer t.targetMu.Unlock()
	t.diagnosticTarget.Store(nil)
	if err := os.Remove(filepath.Join(dir, "active.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncIngressDir(dir)
}

func (v InstalledIngressView) AppSpecSeal(spec swarm.ServiceSpec) ([32]byte, error) {
	body, err := json.Marshal(spec)
	if err != nil {
		return [32]byte{}, errors.New("cannot fingerprint the ingress application spec")
	}
	mac := hmac.New(sha256.New, []byte(v.key))
	_, _ = mac.Write([]byte("fixed-ingress-app-spec-v1\x00"))
	_, _ = mac.Write(body)
	return [32]byte(mac.Sum(nil)), nil
}

func (t *InstalledIngressTrial) BeginAppHandoff(ctx context.Context, v InstalledIngressView, next InstalledIngressDeploy, p *IngressSnapshotPublisher, steady func() bool) (attempted bool, err error) {
	if p == nil {
		return false, errTrialPhase
	}
	return t.saveAppHandoff(ctx, v, nil, next, p, steady)
}

func (t *InstalledIngressTrial) SaveAppHandoff(ctx context.Context, v InstalledIngressView, previous *InstalledIngressDeploy, next InstalledIngressDeploy) error {
	_, err := t.saveAppHandoff(ctx, v, previous, next, nil, nil)
	return err
}

func (t *InstalledIngressTrial) saveAppHandoff(ctx context.Context, v InstalledIngressView, previous *InstalledIngressDeploy, next InstalledIngressDeploy, p *IngressSnapshotPublisher, steady func() bool) (attempted bool, err error) {
	err = t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		i := r.Installed
		if r.Epoch != v.Epoch || r.Phase != ingressTrialConfirmed || i == nil || i.App == nil || i.Draining || i.Rotation != nil || next.Name == "" || next.ID <= 0 {
			return errTrialPhase
		}
		if previous == nil {
			if i.Handoff != "" || i.Deploy != nil || v.Plan.App == nil || i.App.Binding != v.Plan.App.Binding {
				return errTrialPhase
			}
			if p != nil {
				if _, _, err := t.observeAppReady(ctx, r, p, steady, func(ctx context.Context) (string, string, error) {
					return t.probeApp(ctx, r, v, "")
				}); err != nil {
					return err
				}
			}
		} else if i.Deploy == nil || i.Handoff != next.Name || *i.Deploy != *previous || next.ID != previous.ID {
			return errTrialPhase
		}
		i.Handoff = next.Name
		i.Deploy = &next
		attempted = true
		return t.trial.save(r)
	})
	return attempted, err
}

func (t *InstalledIngressTrial) FinishAppHandoff(ctx context.Context, v InstalledIngressView, j InstalledIngressDeploy, binding docker.IngressTask) error {
	return t.trial.txn(ctx, func(_ context.Context, r *ingressTrialRecord) error {
		i := r.Installed
		if r.Epoch != v.Epoch || r.Phase != ingressTrialConfirmed || i == nil || i.App == nil || i.Draining ||
			i.Handoff != j.Name || i.Deploy == nil || *i.Deploy != j {
			return errTrialPhase
		}
		i.App.Binding = binding
		i.Handoff, i.Deploy = "", nil
		return t.trial.save(r)
	})
}

func (v InstalledIngressView) appGeneration(body []byte) (string, error) {
	var graph struct {
		HTTP struct {
			Middlewares map[string]struct{ Plugin map[string]guard.Config }
		}
	}
	if err := json.Unmarshal(body, &graph); err != nil {
		return "", errors.New("invalid installed ingress publisher graph")
	}
	cfg := graph.HTTP.Middlewares[ingressGuardName].Plugin[guard.Module]
	if v.Plan.App == nil || cfg.Host != v.Plan.Host || cfg.Key != v.key || cfg.Generation == "" {
		return "", errors.New("installed ingress publisher did not present its sealed guard identity")
	}
	return cfg.Generation, nil
}

func (t *InstalledIngressTrial) AppWitness(ctx context.Context, epoch string, graph []byte) (string, string, error) {
	v, err := t.View(ctx)
	if err != nil || v.Epoch != epoch {
		return "", "", errors.Join(errTrialEpoch, err)
	}
	generation, err := v.appGeneration(graph)
	if err != nil {
		return "", "", err
	}
	return t.observeApp(ctx, epoch, generation, "", "")
}

var errAppProofLost = errors.New("installed ingress gateway proof is lost; use krill ingress return")

func (t *InstalledIngressTrial) SetReturnFence(held func(string, string) bool) { t.returnHeld = held }

func (t *InstalledIngressTrial) returnFenced(r *ingressTrialRecord) bool {
	return r.Installed.OperationID != "" && (t.returnHeld == nil || t.returnHeld(r.Installed.OperationID, r.Epoch))
}

func (t *InstalledIngressTrial) checkAppAdmission(r *ingressTrialRecord) error {
	if t.returnFenced(r) {
		return errTrialPhase
	}
	if r.Installed.GatewayProofLost || t.lostEpoch == r.Epoch || (r.Installed.GatewayAdmissionRunning && t.admittedEpoch != r.Epoch) {
		return errAppProofLost
	}
	return nil
}

func (t *InstalledIngressTrial) appGatewayTask(ctx context.Context, r *ingressTrialRecord) (string, error) {
	// The rotation CLI may stage a plan from another process; only the live
	// controller can commit it, after checking ownership and the signed route.
	if r.Installed.GatewayProofLost || t.lostEpoch == r.Epoch {
		return "", errAppProofLost
	}
	task, err := t.trial.candidate(ctx, r)
	if err != nil {
		return "", err
	}
	if r.Phase == ingressTrialConfirmed && task != r.Installed.GatewayTask {
		return "", errors.New("installed ingress gateway confirmation is lost; use krill ingress return")
	}
	return task, nil
}

func (t *InstalledIngressTrial) observeApp(ctx context.Context, epoch, want, addr, op string) (task, generation string, err error) {
	err = t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		v, err := installedView(r)
		active := v.Phase == ingressTrialConfirmed || (addr == "" && v.Phase == ingressTrialPending && time.Now().Before(v.Due))
		if err != nil || v.Epoch != epoch || v.Plan.App == nil || v.Draining || !active || (addr != "" && addr != r.Address) {
			return errTrialPhase
		}
		if op == "draining" && (v.Phase != ingressTrialConfirmed || v.Deploy == nil || v.Deploy.VolumeName == "" ||
			(v.Deploy.Phase != InstalledSerialStopOld && v.Deploy.Phase != InstalledSerialStopNew)) {
			return errTrialPhase
		}
		if err := t.checkAppAdmission(r); err != nil {
			return err
		}
		task, generation, err = t.probeApp(ctx, r, v, op)
		if err == nil && generation != want {
			return errors.New("installed ingress gateway did not prove the current generation")
		}
		return err
	})
	return
}

func (t *InstalledIngressTrial) probeApp(ctx context.Context, r *ingressTrialRecord, v InstalledIngressView, op string) (string, string, error) {
	before, err := t.appGatewayTask(ctx, r)
	if err != nil {
		return "", "", err
	}
	p := IngressPublisher{host: v.Plan.Host, key: v.key}
	if err := p.bindPublicACME(r); err != nil {
		return "", "", err
	}
	roots, err := v.Plan.CertificateRoots()
	if err != nil {
		return "", "", err
	}
	generation, err := p.probeOperation(ctx, r.Address, roots, v.Plan.Leaf, op)
	if err != nil {
		return "", "", fmt.Errorf("installed ingress gateway did not prove its route and leaf: %w", err)
	}
	task, err := t.appGatewayTask(ctx, r)
	if err != nil || task != before || (v.Phase == ingressTrialPending && !time.Now().Before(v.Due)) {
		return "", "", errors.Join(errTrialChanged, err)
	}
	return task, generation, nil
}

func (t *InstalledIngressTrial) ValidateAppACME(ctx context.Context, epoch, addr, host string) (task string, err error) {
	err = t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		v, err := installedView(r)
		if err != nil || v.Epoch != epoch || v.Plan.App == nil || v.Plan.ACME == nil || v.Draining ||
			host != v.Plan.Host || addr != r.Address {
			return errTrialPhase
		}
		switch v.Phase {
		case ingressTrialPending:
			if !time.Now().Before(v.Due) || t.trial.checkActor(epoch) != nil {
				return errTrialUnarmed
			}
		case ingressTrialConfirmed:
		default:
			return errTrialPhase
		}
		if err := t.checkAppAdmission(r); err != nil {
			return err
		}
		task, err = t.appGatewayTask(ctx, r)
		return err
	})
	return
}

func (t *InstalledIngressTrial) ObserveApp(ctx context.Context, epoch, addr, host string, p *IngressSnapshotPublisher, steady func() bool) (task, generation string, err error) {
	err = t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		v, err := installedView(r)
		if err != nil || v.Epoch != epoch || v.Phase != ingressTrialConfirmed || v.Plan.App == nil || v.Draining || addr != r.Address || host != v.Plan.Host || host != p.guard.host {
			return errTrialPhase
		}
		task, generation, err = t.observeAppReady(ctx, r, p, steady, func(ctx context.Context) (string, string, error) {
			return t.probeApp(ctx, r, v, "")
		})
		return err
	})
	return
}

func (t *InstalledIngressTrial) observeAppReady(ctx context.Context, r *ingressTrialRecord, p *IngressSnapshotPublisher, steady func() bool, probe func(context.Context) (string, string, error)) (string, string, error) {
	if err := t.checkAppAdmission(r); err != nil {
		return "", "", err
	}
	var probeErr error
	task, generation, err := p.observeReady(func(string) (string, string, error) {
		task, gen, err := probe(ctx)
		probeErr = err
		return task, gen, err
	})
	if err == nil || t.admittedEpoch != r.Epoch || r.Installed.Handoff != "" || r.Installed.Rotation != nil || ctx.Err() == context.Canceled || !steady() {
		return task, generation, err
	}
	// Without an exact ready snapshot, keep traffic closed even when the last
	// accepted proof is still live. Only that proof can distinguish a poll gap.
	if probeErr == nil {
		task, generation, probeErr = probe(ctx)
		if ctx.Err() == context.Canceled || !steady() || (probeErr == nil && task == r.Installed.GatewayTask && generation == t.admittedGeneration) {
			return "", "", err
		}
	}
	t.lostEpoch = r.Epoch
	r.Installed.GatewayProofLost = true
	if saveErr := t.trial.save(r); saveErr != nil {
		slog.Error("record installed ingress gateway proof loss", "err", saveErr)
		return "", "", errors.Join(errAppProofLost, err, saveErr)
	}
	slog.Warn("installed ingress gateway proof lost; use krill ingress return")
	return "", "", errors.Join(errAppProofLost, err)
}

func (t *InstalledIngressTrial) OpenAppAdmission(ctx context.Context, epoch, task, generation string, p *IngressSnapshotPublisher) error {
	return t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		v, err := installedView(r)
		if err != nil || v.Epoch != epoch || v.Phase != ingressTrialConfirmed || v.Plan.App == nil || v.Draining || v.Rotation != nil || task == "" || task != r.Installed.GatewayTask {
			return errTrialPhase
		}
		if err := t.checkAppAdmission(r); err != nil {
			return err
		}
		ready := p.ready.Load()
		if ready == nil || !time.Now().Before(ready.until) || generation != ready.generation {
			return errTrialChanged
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !r.Installed.GatewayAdmissionRunning {
			r.Installed.GatewayAdmissionRunning = true
			if err := t.trial.save(r); err != nil {
				t.lostEpoch = r.Epoch
				slog.Error("record installed ingress admission before opening", "err", err)
				return err
			}
		}
		t.admittedEpoch, t.admittedGeneration = epoch, generation
		return nil
	})
}

func (t *InstalledIngressTrial) CloseAppAdmission(ctx context.Context, epoch string) error {
	return t.trial.txn(ctx, func(_ context.Context, r *ingressTrialRecord) error {
		if r.Epoch != epoch || r.Phase != ingressTrialConfirmed || r.Installed == nil || t.admittedEpoch != epoch || t.checkAppAdmission(r) != nil || r.Installed.Handoff != "" || r.Installed.Rotation != nil {
			return nil
		}
		r.Installed.GatewayAdmissionRunning = false
		if err := t.trial.save(r); err != nil {
			return err
		}
		t.admittedEpoch, t.admittedGeneration = "", ""
		return nil
	})
}

const (
	InstalledSerialStopOld = "volume-stop-old-v1"
	InstalledSerialStopNew = "volume-stop-new"
)

func (t *InstalledIngressTrial) ObserveAppDrain(ctx context.Context, epoch, addr, host string, p *IngressSnapshotPublisher) (string, string, error) {
	if host != p.guard.host {
		return "", "", errTrialChanged
	}
	return p.observeReady(func(generation string) (string, string, error) {
		return t.observeApp(ctx, epoch, generation, addr, "draining")
	})
}

func (t *InstalledIngressTrial) WitnessAppHandoff(ctx context.Context, v InstalledIngressView, p *IngressSnapshotPublisher, op string) error {
	_, _, err := p.observeReady(func(generation string) (string, string, error) {
		var addr string
		witness := *p.guard
		check := func() (task string, err error) {
			err = t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
				rotation := strings.HasPrefix(op, "credential-")
				if rotation {
					if !sameRotationBinding(r, v) || v.Rotation == nil || r.Installed.Rotation == nil || *r.Installed.Rotation != *v.Rotation || !time.Now().Before(v.Rotation.Until) {
						return errTrialPhase
					}
				} else if r.Epoch != v.Epoch || r.Phase != ingressTrialConfirmed || r.Installed == nil || r.Installed.App == nil || r.Installed.Draining ||
					(r.Installed.Handoff == "" && (!strings.HasPrefix(op, "candidate:") || v.Handoff != "" || v.Plan.App == nil || r.Installed.App.Binding != v.Plan.App.Binding)) {
					return errTrialPhase
				}
				if err := witness.bindPublicACME(r); err != nil {
					return err
				}
				addr = r.Address
				task, err = t.trial.candidate(ctx, r)
				if err == nil && rotation && task != v.Rotation.Task {
					return errTrialChanged
				}
				return err
			})
			return
		}
		before, err := check()
		if err != nil {
			return "", "", err
		}
		roots, err := v.Plan.CertificateRoots()
		if err != nil {
			return "", "", err
		}
		got, err := witness.probeOperation(ctx, addr, roots, v.Plan.Leaf, op)
		if err != nil || got != generation {
			return "", "", errors.New("current gateway has not proven the handoff operation")
		}
		after, err := check()
		if err != nil || before != after {
			return "", "", errTrialChanged
		}
		return after, got, nil
	})
	return err
}

func (t *InstalledIngressTrial) ConfirmApp(ctx context.Context, v InstalledIngressView, graph []byte, commit IngressCommit, direct func(context.Context) error) error {
	generation, err := v.appGeneration(graph)
	if err != nil {
		return err
	}
	roots, err := v.Plan.CertificateRoots()
	if err != nil {
		return err
	}
	if direct == nil {
		return errors.New("installed ingress confirmation requires direct route evidence")
	}
	var task string
	if err := t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		if r.Epoch != v.Epoch || r.Phase != ingressTrialPending || r.Installed == nil || r.Installed.App == nil || r.Installed.Draining {
			return errTrialPhase
		}
		var err error
		task, err = t.trial.candidate(ctx, r)
		if err != nil {
			return err
		}
		if i := r.Installed; i.OperationID != "" && (i.OperationID != v.Plan.OperationID || i.PendingTask != task || i.PendingGeneration != generation || t.returnFenced(r)) {
			return errTrialChanged
		}
		// Save the exact witness before confirmation can enable admission.
		r.Installed.GatewayTask = task
		return t.trial.save(r)
	}); err != nil {
		return err
	}
	return t.trial.confirm(ctx, v.Epoch, generation, &IngressPublisher{host: v.Plan.Host, key: v.key}, roots, commit, func(ctx context.Context) error {
		if err := direct(ctx); err != nil {
			return err
		}
		return t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
			if r.Epoch != v.Epoch || r.Phase != ingressTrialPending || r.Installed == nil || r.Installed.GatewayTask != task {
				return errTrialChanged
			}
			current, err := t.trial.candidate(ctx, r)
			if err != nil || current != task {
				return errors.Join(errTrialChanged, err)
			}
			return nil
		})
	})
}

func (t *InstalledIngressTrial) QuiesceApp(ctx context.Context, v InstalledIngressView, stop func(context.Context) error) error {
	if err := t.trial.txn(ctx, func(_ context.Context, r *ingressTrialRecord) error {
		if r.Epoch != v.Epoch || r.Installed == nil || r.Installed.App == nil || r.Installed.Released {
			return errTrialPhase
		}
		if r.Installed.Handoff != "" {
			return errors.New("installed ingress has an unresolved Deploy handoff; guard retained")
		}
		r.Installed.Draining = true
		return t.trial.save(r)
	}); err != nil {
		return err
	}
	if err := stop(ctx); err != nil {
		return err
	}
	return t.trial.txn(ctx, func(_ context.Context, r *ingressTrialRecord) error {
		if r.Epoch != v.Epoch || r.Installed == nil || !r.Installed.Draining || r.Installed.Released {
			return errTrialPhase
		}
		r.Installed.Quiesced = true
		return t.trial.save(r)
	})
}

func (t *InstalledIngressTrial) Watch(ctx context.Context, v InstalledIngressView) error {
	if v.Epoch == "" || v.Released {
		return nil
	}
	return t.trial.watch(ctx, v.Epoch)
}

func (t *InstalledIngressTrial) Return(ctx context.Context, v InstalledIngressView) error {
	if v.Epoch == "" {
		return errTrialEpoch
	}
	if v.Released {
		return nil
	}
	return t.trial.returnTrial(ctx, v.Epoch)
}

func (t *InstalledIngressTrial) CheckMaintenance(ctx context.Context, epoch string) error {
	return t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		v, err := installedView(r)
		if err != nil || v.Epoch != epoch || v.Released {
			return errTrialPhase
		}
		s, err := t.trial.current(ctx, r)
		if err != nil {
			return err
		}
		switch v.Phase {
		case ingressTrialPrepared, ingressTrialArmed:
			if s.Version.Index == r.Version && reflect.DeepEqual(s.Spec, r.Legacy) {
				return nil
			}
		case ingressTrialPending:
			if reflect.DeepEqual(s.Spec, r.Candidate) || (s.Version.Index == r.Version && reflect.DeepEqual(s.Spec, r.Legacy)) {
				return nil
			}
		case ingressTrialConfirmed:
			_, err := t.trial.candidate(ctx, r)
			return err
		case ingressTrialReturned:
			if installedReturnedSpec(s, r) {
				return nil
			}
		}
		return errTrialChanged
	})
}

func installedReturnedSpec(s swarm.Service, r *ingressTrialRecord) bool {
	if s.Version.Index == r.Version && reflect.DeepEqual(s.Spec, r.Legacy) {
		return true
	}
	restored := r.Legacy
	restored.TaskTemplate.ForceUpdate += 2
	return s.Version.Index > r.Version && reflect.DeepEqual(s.Spec, restored)
}

func (t *InstalledIngressTrial) Release(ctx context.Context, epoch string, verifyDirect func(context.Context) error) error {
	return t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		if r.Epoch != epoch || r.Phase != ingressTrialReturned || r.Installed == nil {
			return errTrialPhase
		}
		if r.Installed.Released {
			return nil
		}
		s, err := t.trial.current(ctx, r)
		if err != nil || !installedReturnedSpec(s, r) {
			return errTrialChanged
		}
		task, err := t.trial.serving(ctx, s, r.Node, r.Address)
		if err != nil {
			return err
		}
		if r.Installed.App != nil && r.Installed.ACME == nil {
			if verifyDirect == nil {
				return errors.New("releasing fixed ingress requires direct HTTPS evidence")
			}
			if err := verifyDirect(ctx); err != nil {
				return err
			}
			after, err := t.trial.current(ctx, r)
			if err != nil || !installedReturnedSpec(after, r) {
				return errTrialChanged
			}
			if current, err := t.trial.serving(ctx, after, r.Node, r.Address); err != nil || current != task {
				return errTrialChanged
			}
		}
		r.Installed.Released = true
		return t.trial.save(r)
	})
}
