package traefik

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"

	"github.com/proshik/krill/internal/docker"
)

func TestIngressTrialSpecKeepsPortsStorageAndDirectResolver(t *testing.T) {
	legacy := swarm.ServiceSpec{Annotations: swarm.Annotations{Name: ServiceName, Labels: map[string]string{"legacy": "value"}},
		TaskTemplate: swarm.TaskSpec{ForceUpdate: 12, ContainerSpec: &swarm.ContainerSpec{Image: "traefik:" + TraefikVersion,
			Args: []string{"--providers.swarm.endpoint=unix:///var/run/docker.sock", "--providers.swarm.exposedByDefault=false", "--providers.swarm.network=overlay",
				"--entrypoints.web.address=:80", "--entrypoints.websecure.address=:443", "--providers.http.endpoint=http://127.0.0.1:8080/config",
				"--certificatesresolvers.le.acme.storage=/letsencrypt/acme.json", "--providers.http.headers.X-Krill-Gateway-Provider=fixture-token"},
			Mounts: []mount.Mount{{Type: mount.TypeBind, Source: "/var/run/docker.sock", Target: "/var/run/docker.sock", ReadOnly: true},
				{Type: mount.TypeVolume, Source: "krill-traefik-acme", Target: "/letsencrypt"}}},
			Placement: &swarm.Placement{Constraints: []string{"node.role==manager"}}},
		UpdateConfig: &swarm.UpdateConfig{FailureAction: swarm.UpdateFailureActionRollback}}
	trial, err := ingressTrialSpec(legacy, "epoch", "owner-node", "/protected/plugins")
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(trial.TaskTemplate.ContainerSpec.Args, " ")
	if strings.Contains(args, "providers.swarm") || !strings.Contains(args, ingressPluginArg) || !strings.Contains(args, "/letsencrypt/acme.json") ||
		!strings.Contains(args, "fixture-token") || trial.UpdateConfig.Order != swarm.UpdateOrderStopFirst || trial.UpdateConfig.FailureAction != swarm.UpdateFailureActionPause ||
		trial.TaskTemplate.ForceUpdate != 13 || trial.Labels[docker.IngressGatewayEpochLabel] != "epoch" || len(trial.TaskTemplate.ContainerSpec.Mounts) != 2 {
		t.Fatal("trial lost legacy inputs or kept an independent provider")
	}
	if legacy.Labels[docker.IngressGatewayEpochLabel] != "" || legacy.TaskTemplate.ForceUpdate != 12 || legacy.UpdateConfig.FailureAction != swarm.UpdateFailureActionRollback ||
		legacy.TaskTemplate.ContainerSpec.Mounts[0].Source != "/var/run/docker.sock" {
		t.Fatal("trial mutated the rollback input")
	}
	legacy.TaskTemplate.ContainerSpec.Args = append(legacy.TaskTemplate.ContainerSpec.Args, "--providers.file.filename=/unexpected")
	if _, err := ingressTrialSpec(legacy, "epoch", "owner-node", "/protected/plugins"); err == nil {
		t.Fatal("trial accepted a second route writer")
	}
}

func TestInstalledAppKeepsLegacyACMEAlongsidePrivateResolver(t *testing.T) {
	legacy := []string{"--certificatesresolvers.le.acme.email=operator@example.test", "--certificatesresolvers.le.acme.httpchallenge=true", "--certificatesresolvers.le.acme.storage=/letsencrypt/acme.json"}
	candidate := installedAppGatewayArgs(slices.Clone(legacy), &InstalledIngressACME{Directory: "https://10.2.3.4/directory"})
	for _, arg := range append(legacy, "--certificatesresolvers.le-alpn.acme.storage=/letsencrypt/acme-alpn.json",
		"--certificatesresolvers.le-alpn.acme.email=operator@example.test", "--certificatesresolvers.le-alpn.acme.tlschallenge=true") {
		if !slices.Contains(candidate, arg) {
			t.Errorf("candidate lost resolver argument %q", arg)
		}
	}
}

func TestInstalledIngressLetsEncryptUsesProductionAndSystemRoots(t *testing.T) {
	policy := InstalledIngressACME{LetsEncrypt: true}
	want := []string{
		"--certificatesresolvers.le-alpn.acme.caserver=https://acme-v02.api.letsencrypt.org/directory",
		"--certificatesresolvers.le-alpn.acme.email=operator@example.test",
		"--certificatesresolvers.le-alpn.acme.storage=/letsencrypt/acme-alpn-public.json",
		"--certificatesresolvers.le-alpn.acme.tlschallenge=true",
	}
	if got := policy.resolverArgs("operator@example.test"); !slices.Equal(got, want) {
		t.Errorf("public resolver args = %v, want %v", got, want)
	}
	if roots, err := (InstalledIngressPlan{ACME: &policy}).CertificateRoots(); roots != nil || err != nil {
		t.Errorf("public leaf must use the system TLS roots: %v", err)
	}
	for _, invalid := range []InstalledIngressACME{
		{LetsEncrypt: true, Directory: "https://ca.example.test/dir"},
		{LetsEncrypt: true, Roots: "custom roots"},
		{LetsEncrypt: true, TestHours: 1},
	} {
		if _, err := (InstalledIngressPlan{ACME: &invalid}).CertificateRoots(); err == nil {
			t.Errorf("accepted a conflicting sealed public policy: %+v", invalid)
		}
	}
}

func TestPublicIngressRequiresDedicatedStoreAndAcceptsRenewal(t *testing.T) {
	const host = "hook.example.test"
	first, renewed := []byte("first fixture leaf"), []byte("renewed fixture leaf")
	path := filepath.Join(t.TempDir(), "acme-alpn-public.json")
	write := func(resolver, name string, leaf []byte) {
		t.Helper()
		b, err := json.Marshal(map[string]any{resolver: map[string]any{"Certificates": []any{
			map[string]any{"domain": map[string]string{"main": name}, "certificate": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf})},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ resolver, name string }{{"le", host}, {"le-alpn", "foreign.example.test"}} {
		write(tc.resolver, tc.name, first)
		if matchPublicACMELeaf(path, host, first) == nil {
			t.Fatalf("accepted the non-dedicated certificate: %+v", tc)
		}
	}
	write("le-alpn", host, first)
	if err := matchPublicACMELeaf(path, host, first); err != nil {
		t.Fatal(err)
	}
	write("le-alpn", host, renewed)
	if err := matchPublicACMELeaf(path, host, renewed); err != nil || matchPublicACMELeaf(path, host, first) == nil {
		t.Fatalf("renewed leaf did not supersede the old one: %v", err)
	}
}

func TestInstalledIngressACMEUsesExplicitCARoots(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true,
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	bundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	const directory = "https://10.1.2.3:14000/dir"
	policy, err := NewInstalledIngressACME(directory, bundle, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := x509.NewCertPool()
	want.AppendCertsFromPEM(bundle)
	got, err := (InstalledIngressPlan{ACME: policy}).CertificateRoots()
	if err != nil || got == nil || !got.Equal(want) {
		t.Fatalf("expected only the private CA roots: %v", err)
	}
	wantArgs := []string{
		"--certificatesresolvers.le-alpn.acme.caserver=https://10.1.2.3:14000/dir",
		"--certificatesresolvers.le-alpn.acme.email=operator@example.test",
		"--certificatesresolvers.le-alpn.acme.storage=/letsencrypt/acme-alpn.json",
		"--certificatesresolvers.le-alpn.acme.tlschallenge=true",
		fmt.Sprintf("--certificatesresolvers.le-alpn.acme.cacertificates=/plugins-local/acme-roots-%x.pem", sha256.Sum256(bundle)),
		"--certificatesresolvers.le-alpn.acme.certificatesduration=1",
	}
	if got := policy.resolverArgs("operator@example.test"); !slices.Equal(got, wantArgs) {
		t.Errorf("private resolver args = %v, want %v", got, wantArgs)
	}
	for _, tc := range []struct {
		name, endpoint string
		roots          []byte
		hours          int
	}{
		{"public IP", "https://192.0.2.1/dir", bundle, 0},
		{"named CA", "https://ca.example.test/dir", bundle, 0},
		{"plain HTTP", "http://10.1.2.3/dir", bundle, 0},
		{"embedded credentials", "https://fixture@10.1.2.3/dir", bundle, 0},
		{"extra PEM data", directory, append(append([]byte(nil), bundle...), []byte("unrelated text")...), 0},
		{"missing roots", directory, nil, 0},
		{"duration out of range", directory, bundle, 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if p, err := NewInstalledIngressACME(tc.endpoint, tc.roots, tc.hours); err == nil || p != nil {
				t.Fatal("unexpectedly accepted an invalid private ACME policy")
			}
		})
	}
}

func TestInstalledIngressPublishesResolverOnlyAfterGatewaySettles(t *testing.T) {
	const host, addr = "scope.example.test", "127.0.0.1:443"
	taskSpec := swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: "traefik:fixture", Args: []string{"--entrypoints.websecure.address=:443"}}, ForceUpdate: 2}
	spec := swarm.ServiceSpec{Annotations: swarm.Annotations{Name: ServiceName}, TaskTemplate: taskSpec,
		Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: new(uint64(1))}},
		EndpointSpec: &swarm.EndpointSpec{Ports: []swarm.PortConfig{
			{Protocol: swarm.PortConfigProtocolTCP, PublishedPort: 80, TargetPort: 80, PublishMode: swarm.PortConfigPublishModeHost},
			{Protocol: swarm.PortConfigProtocolTCP, PublishedPort: 443, TargetPort: 443, PublishMode: swarm.PortConfigPublishModeHost},
		}}}
	var settled atomic.Bool
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch strings.TrimPrefix(r.URL.Path, "/v1.47") {
		case "/info":
			fmt.Fprint(w, `{"Swarm":{"NodeID":"manager","ControlAvailable":true,"Managers":1,"Cluster":{"ID":"cluster"}}}`)
		case "/services/gateway":
			state := swarm.UpdateStateUpdating
			if settled.Load() {
				state = swarm.UpdateStateCompleted
			}
			json.NewEncoder(w).Encode(swarm.Service{ID: "gateway", Meta: swarm.Meta{Version: swarm.Version{Index: 2}}, Spec: spec, UpdateStatus: &swarm.UpdateStatus{State: state}})
		case "/volumes/" + trialACMEVolume:
			fmt.Fprintf(w, `{"Name":%q,"Driver":"local","Scope":"local","CreatedAt":"created","Mountpoint":"/acme"}`, trialACMEVolume)
		case "/tasks":
			json.NewEncoder(w).Encode([]swarm.Task{{ID: "candidate", NodeID: "manager", ServiceID: "gateway", Spec: taskSpec,
				Status: swarm.TaskStatus{State: swarm.TaskStateRunning, ContainerStatus: &swarm.ContainerStatus{ContainerID: "box"}}}})
		case "/containers/box/json":
			fmt.Fprint(w, `{"State":{"Running":true},"Config":{"Cmd":["--entrypoints.websecure.address=:443"],"Labels":{"com.docker.swarm.task.id":"candidate"}},"NetworkSettings":{"Ports":{"80/tcp":[{"HostIp":"0.0.0.0","HostPort":"80"}],"443/tcp":[{"HostIp":"0.0.0.0","HostPort":"443"}]}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer engine.Close()
	api, err := client.NewClientWithOpts(client.WithHost(engine.URL), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	trial, err := OpenInstalledIngressTrial(api, filepath.Join(t.TempDir(), "trial"), true)
	if err != nil {
		t.Fatal(err)
	}
	record := ingressTrialRecord{Epoch: "live", Phase: ingressTrialPending, Deadline: time.Now().Add(time.Minute),
		Service: "gateway", Cluster: "cluster", Node: "manager", Volume: "created|/acme", Address: addr, OldTask: "legacy", Version: 1, Candidate: spec,
		Installed: &installedIngressIntent{Key: "fixture", Generation: "pending", InstalledIngressPlan: InstalledIngressPlan{
			Host: host, App: &InstalledIngressApp{Address: addr}, ACME: &InstalledIngressACME{LetsEncrypt: true},
		}}}
	if err := trial.trial.save(&record); err != nil {
		t.Fatal(err)
	}
	actor, err := trial.trial.lockRecovery(record.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	defer actor.Close()
	v, err := trial.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	pub := trial.AppPublisher(v, "fixture-cert", "fixture-key")
	graph := func(context.Context) (map[string]any, error) {
		return map[string]any{"http": map[string]any{"routers": map[string]any{"app": map[string]any{
			"rule": "Host(`" + host + "`)", "tls": map[string]any{"certResolver": "le-alpn"},
		}}}}, nil
	}
	if _, err := trial.ValidateAppACME(t.Context(), v.Epoch, addr, host); err == nil {
		t.Fatal("validation already admits the updating candidate")
	}
	body, err := pub.Refresh(t.Context(), graph)
	if err != nil || !strings.Contains(body, `"tls":{}`) || strings.Contains(body, `"certResolver"`) {
		t.Fatalf("updating candidate must have TLS but not an ACME resolver: %s, %v", body, err)
	}
	settled.Store(true)
	if task, err := trial.ValidateAppACME(t.Context(), v.Epoch, addr, host); err != nil || task != "candidate" {
		t.Fatalf("settled candidate cannot validate: task=%q: %v", task, err)
	}
	body, err = pub.Refresh(t.Context(), graph)
	if err != nil || !strings.Contains(body, `"certResolver":"le-alpn"`) {
		t.Fatalf("settled candidate must publish the resolver: %s, %v", body, err)
	}
}

func TestGatewayRotationCheckpointKeepsCommittedCredentialAfterReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ingress")
	api, err := client.NewClientWithOpts(client.WithHost("unix:///nonexistent-fixture.sock"), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	trial, err := OpenInstalledIngressTrial(api, dir, true)
	if err != nil {
		t.Fatal(err)
	}
	old, next := sha256.Sum256([]byte("old fixture credential")), sha256.Sum256([]byte("new fixture credential"))
	rotation := InstalledGatewayRotation{Old: old, Next: next, Task: "gateway-task", Until: time.Now().Add(-time.Minute), Committed: true}
	record := ingressTrialRecord{Epoch: "live", Phase: ingressTrialConfirmed, Installed: &installedIngressIntent{
		Key: "fixture", Generation: "serving", Rotation: &rotation, InstalledIngressPlan: InstalledIngressPlan{
			App: &InstalledIngressApp{GatewayCert: next},
		},
	}}
	if err := trial.trial.save(&record); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenInstalledIngressTrial(api, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	v, err := reopened.View(t.Context())
	if err != nil || v.Rotation == nil || !v.Rotation.Committed || v.Plan.App.GatewayCert != next {
		t.Fatalf("reopen did not retain the committed pin: %v", err)
	}
	if err := reopened.SaveAppHandoff(t.Context(), v, nil, InstalledIngressDeploy{Name: "handoff", ID: 1}); err == nil {
		t.Fatal("Deploy can start during rotation recovery")
	}
	stale := v
	staleRotation := *v.Rotation
	staleRotation.Committed = false
	stale.Rotation = &staleRotation
	staleApp := *v.Plan.App
	staleApp.GatewayCert = old
	stale.Plan.App = &staleApp
	if err := reopened.FinishGatewayRotation(t.Context(), stale); err == nil {
		t.Fatal("stale pre-commit view could clear the committed checkpoint")
	}
	if err := reopened.FinishGatewayRotation(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	v, err = trial.View(t.Context())
	if err != nil || v.Rotation != nil || v.Plan.App.GatewayCert != next {
		t.Fatalf("completed recovery did not retain only the committed pin: %v", err)
	}
	record.Installed.App.GatewayCert = old
	if err := trial.trial.save(&record); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.View(t.Context()); err == nil {
		t.Fatal("an inconsistent committed checkpoint was accepted")
	}
}

func TestIngressTrialReturnOnlyAppliesToMatchingPendingEpoch(t *testing.T) {
	now := time.Now()
	r := ingressTrialRecord{Epoch: "live", Phase: ingressTrialPending, Deadline: now.Add(time.Minute)}
	if r.returnDue("old", now.Add(time.Hour)) || r.returnDue("live", now) || !r.returnDue("live", now.Add(time.Minute)) {
		t.Fatal("pending recovery ignored the epoch or deadline")
	}
	r.Phase = ingressTrialReturning
	if !r.returnDue("live", now) || r.returnDue("old", now) {
		t.Fatal("manual return did not fence the requested epoch")
	}
	r.Phase = ingressTrialReturned
	if r.returnDue("live", now.Add(time.Hour)) {
		t.Fatal("an old actor could return a completed trial")
	}
}

func TestInstalledIngressReturnRetainsGuardWhenStopIsUnverified(t *testing.T) {
	trial, err := OpenInstalledIngressTrial(&client.Client{}, filepath.Join(t.TempDir(), "trial"), true)
	if err != nil {
		t.Fatal(err)
	}
	intent := &installedIngressIntent{InstalledIngressPlan: InstalledIngressPlan{App: &InstalledIngressApp{}}, Key: "fixture", Generation: "ready"}
	record := &ingressTrialRecord{Epoch: "installed", Phase: ingressTrialConfirmed, Installed: intent}
	if err := trial.trial.save(record); err != nil {
		t.Fatal(err)
	}
	view, err := trial.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	stopErr := errors.New("unknown helper state")
	err = trial.QuiesceApp(t.Context(), view, func(ctx context.Context) error {
		held, err := trial.View(ctx)
		if err != nil || !held.Draining {
			t.Fatalf("admission was not durably closed before stop: %v", err)
		}
		return stopErr
	})
	if !errors.Is(err, stopErr) {
		t.Fatalf("unknown stop state was not reported: %v", err)
	}
	if err := trial.Return(t.Context(), view); !errors.Is(err, ErrInstalledIngressNotQuiesced) {
		t.Fatalf("return did not refuse to unguard: %v", err)
	}
}

func TestInstalledHandoffCannotFinishFromAStaleCheckpoint(t *testing.T) {
	trial, err := OpenInstalledIngressTrial(&client.Client{}, filepath.Join(t.TempDir(), "trial"), true)
	if err != nil {
		t.Fatal(err)
	}
	old := docker.IngressTask{AppID: 7, TaskID: "old"}
	canonical := docker.IngressTask{AppID: 7, TaskID: "canonical"}
	intent := &installedIngressIntent{InstalledIngressPlan: InstalledIngressPlan{App: &InstalledIngressApp{Binding: old}}, Key: "fixture", Generation: "ready"}
	if err := trial.trial.save(&ingressTrialRecord{Epoch: "installed", Phase: ingressTrialConfirmed, Installed: intent}); err != nil {
		t.Fatal(err)
	}
	view, err := trial.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	j := InstalledIngressDeploy{ID: 9, Name: "standby", Phase: "apply"}
	if err := trial.SaveAppHandoff(t.Context(), view, nil, j); err != nil {
		t.Fatal(err)
	}
	next := j
	next.Phase, next.Canonical = "cleanup", canonical
	if err := trial.SaveAppHandoff(t.Context(), view, &j, next); err != nil {
		t.Fatal(err)
	}
	if err := trial.FinishAppHandoff(t.Context(), view, j, old); !errors.Is(err, errTrialPhase) {
		t.Fatalf("stale checkpoint finished the deployment: %v", err)
	}
	reopened, err := OpenInstalledIngressTrial(&client.Client{}, trial.trial.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	v, err := reopened.View(t.Context())
	if err != nil || v.Deploy == nil || *v.Deploy != next || v.Plan.App.Binding != old {
		t.Fatal("the sealed checkpoint or source binding was not retained")
	}
	if err := reopened.FinishAppHandoff(t.Context(), v, next, canonical); err != nil {
		t.Fatal(err)
	}
	v, err = trial.View(t.Context())
	if err != nil || v.Handoff != "" || v.Deploy != nil || v.Plan.App.Binding != canonical {
		t.Fatal("the settled canonical task was not installed")
	}
}

func TestIngressTrialRecoveryLockIsBoundToEpoch(t *testing.T) {
	g := ingressGatewayTrial{dir: t.TempDir()}
	old, err := g.lockRecovery("old")
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if err := g.checkActor("current"); !errors.Is(err, errTrialUnarmed) {
		t.Fatalf("stale recovery actor counted as armed: %v", err)
	}
	current, err := g.lockRecovery("current")
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	if err := g.checkActor("current"); err != nil {
		t.Fatalf("current recovery actor not detected: %v", err)
	}
}

func TestIngressTrialWrongKeyCannotAdvertiseRecovery(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	api := &client.Client{}
	owner, err := openIngressGatewayTrial(api, dir, [32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := openIngressGatewayTrial(api, dir, [32]byte{2})
	if err != nil {
		t.Fatal(err)
	}
	epoch := "current"
	if err := owner.save(&ingressTrialRecord{Epoch: epoch, Phase: ingressTrialArmed, Deadline: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	entered, proceed := make(chan struct{}, 1), make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- wrong.watch(trialPausedContext{ctx, entered, proceed}, epoch) }()
	select {
	case <-entered:
	case <-ctx.Done():
		close(proceed)
		t.Fatal("watchdog did not try to enter the journal transaction")
	}
	armErr := owner.checkActor(epoch)
	close(proceed)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "cannot authenticate ingress trial journal") {
		t.Fatalf("watchdog did not refuse the wrong key: %v", err)
	}
	if !errors.Is(armErr, errTrialUnarmed) {
		t.Fatalf("unauthenticated watchdog appeared armed: %v", armErr)
	}
}

type trialPausedContext struct {
	context.Context
	entered chan<- struct{}
	proceed <-chan struct{}
}

func (c trialPausedContext) Deadline() (time.Time, bool) {
	select {
	case c.entered <- struct{}{}:
	default:
	}
	<-c.proceed
	return c.Context.Deadline()
}
