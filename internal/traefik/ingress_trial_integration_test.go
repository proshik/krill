//go:build integration

package traefik

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/testcontainers/testcontainers-go"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/proshik/krill/internal/docker"
	guard "github.com/proshik/krill/internal/traefik/ingressguard"
)

const (
	trialApp   = "app.trial.example.test"
	trialPanel = "panel.trial.example.test"
	trialPlain = "plain.trial.example.test"
	trialToken = "X-Krill-Gateway-Provider"
)

func TestIngressGatewayTrial(t *testing.T) {
	ip := trialFixtureIP(t)
	ctx, cancel := context.WithTimeout(t.Context(), 114*time.Second)
	defer cancel()
	api, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	eng, err := docker.NewEngine(os.Getenv("DOCKER_HOST"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := api.Info(ctx)
	if err != nil || info.Swarm.Nodes != 1 || !info.Swarm.ControlAvailable || info.Driver != "vfs" {
		t.Fatalf("need the disposable vfs Swarm: %v", err)
	}
	for _, image := range []string{gateWhoami, "traefik:" + TraefikVersion, testcontainers.ReaperDefaultImage} {
		if _, err := api.ImageInspect(ctx, image); err != nil {
			t.Fatal(err)
		}
	}
	if services, err := api.ServiceList(ctx, swarm.ServiceListOptions{}); err != nil || len(services) != 0 {
		t.Fatalf("trial requires an empty fixture Swarm: count=%d err=%v", len(services), err)
	}
	vol, err := api.VolumeCreate(ctx, volume.CreateOptions{Name: trialACMEVolume, Driver: "local"})
	if err != nil {
		t.Fatal(err)
	}
	leaf, roots := trialCertificate(t, vol.Mountpoint)
	// The files are fixture-only; the volume and original resolver stay mounted in both modes.
	sentinel := []byte("fixture-original-acme-storage\n")
	if err := os.WriteFile(filepath.Join(vol.Mountpoint, "original-state"), sentinel, 0o600); err != nil {
		t.Fatal(err)
	}
	ore, err := tcnetwork.New(ctx, tcnetwork.WithDriver("overlay"), tcnetwork.WithAttachable())
	if err != nil {
		t.Fatal(err)
	}
	panel, err := testcontainers.Run(ctx, gateWhoami, tcnetwork.WithNetwork([]string{"fixture-trial-panel"}, ore),
		testcontainers.WithCmd("--name=fixture-trial-panel", "--port=8192"), testcontainers.WithWaitStrategy(wait.ForLog("Starting up on port")))
	defer testcontainers.CleanupContainer(t, panel)
	if err != nil {
		t.Fatal(err)
	}
	appLabels := map[string]string{
		"traefik.enable": "true", "traefik.http.services.trial-app.loadbalancer.server.port": "8191",
		"traefik.http.routers.trial-app.rule": "Host(`" + trialApp + "`)", "traefik.http.routers.trial-app.entrypoints": "websecure",
		"traefik.http.routers.trial-app.tls": "true", "traefik.http.routers.trial-app.service": "trial-app",
		"traefik.http.routers.trial-plain.rule": "Host(`" + trialPlain + "`)", "traefik.http.routers.trial-plain.entrypoints": "web",
		"traefik.http.routers.trial-plain.service": "trial-app",
	}
	app, err := api.ServiceCreate(ctx, swarm.ServiceSpec{
		Annotations: swarm.Annotations{Name: "fixture-trial-app", Labels: appLabels},
		TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: gateWhoami, Args: []string{"--name=fixture-trial-app", "--port=8191"}},
			Networks: []swarm.NetworkAttachmentConfig{{Target: ore.ID}}},
	}, swarm.ServiceCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var vip string
	trialWait(t, ctx, "overlay app VIP", func(ctx context.Context) error {
		s, _, err := api.ServiceInspectWithRaw(ctx, app.ID, swarm.ServiceInspectOptions{})
		if err != nil {
			return err
		}
		for _, a := range s.Endpoint.VirtualIPs {
			if a.NetworkID == ore.ID {
				vip, _, _ = strings.Cut(a.Addr, "/")
				return nil
			}
		}
		return errors.New("no VIP")
	})
	publisher, err := NewIngressPublisher(trialApp)
	if err != nil {
		t.Fatal(err)
	}
	legacyGraph := trialGraph(vip, false)
	candidateGraph := trialGraph(vip, true)
	gen, err := publisher.Protect(candidateGraph)
	if err != nil {
		t.Fatal(err)
	}
	legacyJSON, err := json.Marshal(legacyGraph)
	if err != nil {
		t.Fatal(err)
	}
	candidateJSON, err := json.Marshal(candidateGraph)
	if err != nil {
		t.Fatal(err)
	}
	token := rand.Text()
	listener, err := net.Listen("tcp4", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	var unavailable atomic.Bool
	provider := &http.Server{ReadHeaderTimeout: 2 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(trialToken) != token {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/legacy":
			_, _ = w.Write(legacyJSON)
		case "/candidate":
			_, _ = w.Write(candidateJSON)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	defer provider.Close()
	go func() { _ = provider.Serve(listener) }()
	endpoint := "http://" + listener.Addr().String()
	stock := TraefikSpec([]string{ore.Name}, AcmeConfig{}, PanelProvider{Endpoint: endpoint + "/legacy", Header: trialToken, Token: token})
	if err := eng.ServiceDeploy(ctx, stock); err != nil {
		t.Fatal("could not create fixture legacy gateway")
	}

	var key [32]byte
	rand.Read(key[:])
	journal := t.TempDir()
	if err := os.Chmod(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	ctl, err := openIngressGatewayTrial(api, journal, key)
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort(ip, "443")
	routes := func(ctx context.Context, state string) error {
		for _, v := range []struct{ host, port, body string }{{trialApp, "443", "fixture-trial-app"}, {trialPlain, "80", "fixture-trial-app"}, {trialPanel, "443", "fixture-trial-panel"}} {
			if err := checkTrialRoute(ctx, ip, v.host, v.port, v.body, state, roots, leaf); err != nil {
				return err
			}
		}
		return nil
	}
	trialWait(t, ctx, "initial ordinary site and panel", func(ctx context.Context) error { return routes(ctx, "legacy") })
	baseline, cluster, node, storage, err := ctl.gateway(ctx, ServiceName)
	if err != nil {
		t.Fatal(err)
	}
	oldTask, err := ctl.serving(ctx, baseline, node, addr)
	if err != nil {
		t.Fatal(err)
	}
	assertUnchanged := func(before uint64) {
		t.Helper()
		s, _, err := api.ServiceInspectWithRaw(ctx, baseline.ID, swarm.ServiceInspectOptions{})
		if err != nil || s.Version.Index != before {
			t.Fatalf("refused operation changed the gateway: before=%d after=%d err=%v", before, s.Version.Index, err)
		}
	}
	prepare := func(window time.Duration) string {
		t.Helper()
		epoch, err := ctl.prepare(ctx, addr, "/lab/product-plugins", endpoint+"/candidate", window)
		if err != nil {
			t.Fatal(err)
		}
		blob, err := os.ReadFile(filepath.Join(journal, "trial"))
		if err != nil || bytes.Contains(blob, []byte(token)) {
			t.Fatal("trial journal is unreadable or leaked the provider token")
		}
		return epoch
	}
	phase := func(epoch, want string) error {
		return ctl.txn(ctx, func(_ context.Context, r *ingressTrialRecord) error {
			if r.Epoch != epoch || r.Phase != want {
				return fmt.Errorf("want phase %s, got %s", want, r.Phase)
			}
			return nil
		})
	}
	preflight := func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/candidate", nil)
		if err != nil {
			return err
		}
		req.Header.Set(trialToken, token)
		transport := &http.Transport{DisableKeepAlives: true}
		defer transport.CloseIdleConnections()
		resp, err := transport.RoundTrip(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(body, candidateJSON) {
			return errors.New("fixture provider did not serve its expected protected graph")
		}
		return routes(ctx, "legacy")
	}
	epoch := prepare(28 * time.Second)
	if err := ctl.apply(ctx, epoch, preflight); !errors.Is(err, errTrialUnarmed) {
		t.Fatalf("expected unarmed refusal: %v", err)
	}
	assertUnchanged(baseline.Version.Index)
	firstActor := startTrialWatchdog(t, journal, epoch, key)
	trialWait(t, ctx, "watchdog armed", func(context.Context) error { return phase(epoch, ingressTrialArmed) })
	firstActor.kill(t)
	if err := ctl.apply(ctx, epoch, preflight); !errors.Is(err, errTrialUnarmed) {
		t.Fatalf("expected dead watchdog refusal despite armed journal: %v", err)
	}
	assertUnchanged(baseline.Version.Index)
	watch := startTrialWatchdog(t, journal, epoch, key)
	trialWait(t, ctx, "watchdog holds independent lock", func(context.Context) error { return ctl.checkActor(epoch) })
	unavailable.Store(true)
	if err := ctl.apply(ctx, epoch, preflight); err == nil {
		t.Fatal("unready provider allowed an apply")
	}
	unavailable.Store(false)
	assertUnchanged(baseline.Version.Index)
	if err := ctl.apply(ctx, epoch, preflight); err != nil {
		t.Fatal(err)
	}
	trialWait(t, ctx, "ordinary routes in candidate", func(ctx context.Context) error { return routes(ctx, "candidate") })
	var task string
	trialWait(t, ctx, "candidate settled and serving", func(ctx context.Context) error {
		return ctl.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) (err error) {
			task, err = ctl.candidate(ctx, r)
			return err
		})
	})
	if task == oldTask {
		t.Fatal("candidate reused legacy task")
	}
	cand, _, _, _, err := ctl.gateway(ctx, baseline.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.ServiceDeploy(ctx, stock); err == nil {
		t.Fatal("stock legacy writer overwrote the candidate")
	}
	assertUnchanged(cand.Version.Index)
	if err := ctl.confirm(ctx, epoch, "wrong-generation", publisher, roots, nil, func(ctx context.Context) error { return routes(ctx, "candidate") }); err == nil {
		t.Fatal("confirmation accepted the wrong generation")
	}
	denied := errors.New("operator rights changed")
	if err := ctl.confirm(ctx, epoch, gen, publisher, roots, func(context.Context, func() error) error { return denied }, func(ctx context.Context) error { return routes(ctx, "candidate") }); !errors.Is(err, denied) {
		t.Fatalf("expected final authority refusal, got %v", err)
	}
	if err := phase(epoch, ingressTrialPending); err != nil {
		t.Fatal(err)
	}
	if err := ctl.confirm(ctx, epoch, gen, publisher, roots, nil, func(ctx context.Context) error { return routes(ctx, "candidate") }); err != nil {
		t.Fatal(err)
	}
	watch.ok(t)
	assertUnchanged(cand.Version.Index)
	t.Logf("PASS trial and confirmed guard generation: same service %s, version %d -> %d, replacement task %s, ordinary HTTP and verified HTTPS app/panel", baseline.ID, baseline.Version.Index, cand.Version.Index, task)
	if err := ctl.returnTrial(ctx, epoch); err != nil {
		t.Fatal(err)
	}
	trialWait(t, ctx, "manual return routes", func(ctx context.Context) error { return routes(ctx, "legacy") })
	checkReturn := func(previous string, force uint64) uint64 {
		t.Helper()
		var version uint64
		trialWait(t, ctx, "original spec, ports, volume and a settled new task", func(ctx context.Context) error {
			now, cl, n, store, err := ctl.gateway(ctx, baseline.ID)
			if err != nil {
				return err
			}
			want := baseline.Spec
			want.TaskTemplate.ForceUpdate = force
			state, err := os.ReadFile(filepath.Join(vol.Mountpoint, "original-state"))
			if err != nil || !bytes.Equal(state, sentinel) || cl != cluster || n != node || store != storage || !reflect.DeepEqual(now.Spec, want) {
				return errors.New("legacy spec or ACME volume changed")
			}
			current, err := ctl.serving(ctx, now, n, addr)
			if err != nil || current == previous {
				return errors.New("legacy replacement is not settled and serving")
			}
			version = now.Version.Index
			return nil
		})
		return version
	}
	beforeTimeout := checkReturn(task, baseline.Spec.TaskTemplate.ForceUpdate+2)
	t.Logf("PASS manual return of same service: version %d, original spec and ACME volume, ordinary routes restored", beforeTimeout)

	secondEpoch := prepare(22 * time.Second)
	if err := ctl.returnTrial(ctx, epoch); !errors.Is(err, errTrialEpoch) {
		t.Fatalf("old return was not refused: %v", err)
	}
	if err := ctl.apply(ctx, epoch, preflight); !errors.Is(err, errTrialEpoch) {
		t.Fatalf("old apply was not refused: %v", err)
	}
	assertUnchanged(beforeTimeout)
	watch = startTrialWatchdog(t, journal, secondEpoch, key)
	trialWait(t, ctx, "second watchdog armed", func(context.Context) error { return phase(secondEpoch, ingressTrialArmed) })
	if err := ctl.apply(ctx, secondEpoch, preflight); err != nil {
		t.Fatal(err)
	}
	trialWait(t, ctx, "second candidate served", func(ctx context.Context) error { return routes(ctx, "candidate") })
	trialWait(t, ctx, "second serving task", func(ctx context.Context) error {
		return ctl.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) (err error) {
			task, err = ctl.candidate(ctx, r)
			return err
		})
	})
	watch.kill(t)
	unavailable.Store(true)
	watch = startTrialWatchdog(t, journal, secondEpoch, key)
	watch.ok(t)
	if err := phase(secondEpoch, ingressTrialReturned); err != nil {
		t.Fatal(err)
	}
	if err := ctl.confirm(ctx, secondEpoch, gen, publisher, roots, nil, func(ctx context.Context) error { return routes(ctx, "candidate") }); !errors.Is(err, errTrialPhase) {
		t.Fatalf("expired trial could confirm: %v", err)
	}
	trialWait(t, ctx, "legacy app from Swarm alone", func(ctx context.Context) error {
		return checkTrialRoute(ctx, ip, trialPlain, "80", "fixture-trial-app", "legacy", roots, leaf)
	})
	v := checkReturn(task, baseline.Spec.TaskTemplate.ForceUpdate+4)
	unavailable.Store(false)
	trialWait(t, ctx, "panel and HTTPS on original certificate after publisher recovery", func(ctx context.Context) error { return routes(ctx, "legacy") })
	t.Logf("PASS timeout return after recovery process restart with provider unavailable: version %d, same ports/storage/spec and ordinary routes restored", v)
}

func trialFixtureIP(t *testing.T) string {
	t.Helper()
	if os.Getenv("KRILL_INGRESS_FIXTURE") != "isolated-dind" || os.Getenv("DOCKER_HOST") != "unix:///var/run/docker.sock" ||
		os.Getenv("TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE") != "/var/run/docker.sock" {
		t.Skip("use the isolated ingress gate runner")
	}
	if _, err := os.Stat("/.dockerenv"); err != nil {
		t.Fatal("gateway trial only runs inside the disposable container")
	}
	ip := os.Getenv("KRILL_FIXTURE_IP")
	parsed, err := netip.ParseAddr(ip)
	if err != nil || !parsed.Is4() || !parsed.IsPrivate() || !localIngressIP(ip) {
		t.Fatal("invalid local nested fixture address")
	}
	return ip
}

func TestInstalledGuardCompletesStreamingResponses(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	nw, err := tcnetwork.New(ctx, tcnetwork.WithInternal())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nw.Remove(context.Background()) })
	api, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	info, err := api.NetworkInspect(ctx, nw.ID, network.InspectOptions{})
	if err != nil || len(info.IPAM.Config) == 0 {
		t.Fatalf("inspect private test network: %v", err)
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort(info.IPAM.Config[0].Gateway, "8443"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	const helper = "helper-fixture.ingress.invalid"
	const key = "fixture-key-not-used-outside-this-test"
	root := t.TempDir()
	_, roots := trialCertificate(t, root, helper)
	certPath, keyPath := filepath.Join(root, "fixture.crt"), filepath.Join(root, "fixture.key")
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	nextDir := t.TempDir()
	nextDER, _ := trialCertificate(t, nextDir)
	nextCredential := fmt.Sprintf("%x", sha256.Sum256(nextDER))
	nextCert, nextKey := guard.CredentialPaths(nextCredential)
	if err := os.MkdirAll(filepath.Join(root, filepath.Dir(nextCert)), 0o700); err != nil {
		t.Fatal(err)
	}
	for src, dst := range map[string]string{"fixture.crt": nextCert, "fixture.key": nextKey} {
		data, err := os.ReadFile(filepath.Join(nextDir, src))
		if err != nil {
			t.Fatal(err)
		}
		if src == "fixture.crt" && !roots.AppendCertsFromPEM(data) {
			t.Fatal("cannot trust second client credential")
		}
		if err := os.WriteFile(filepath.Join(root, dst), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	payload := strings.Repeat("streamed fixture\n", 1024)
	entered := make(chan string, 1)
	release := make(chan struct{})
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	backend := &http.Server{Protocols: protocols, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			entered <- string(body)
			select {
			case <-r.Context().Done():
				return
			case <-release:
			}
		}
		if r.Header.Get("Accept-Encoding") == "gzip" {
			w.Header().Set("Content-Encoding", "gzip")
		}
		w.(http.Flusher).Flush()
		if w.Header().Get("Content-Encoding") == "gzip" {
			z := gzip.NewWriter(w)
			_, _ = io.WriteString(z, payload)
			_ = z.Close()
		} else {
			_, _ = io.WriteString(w, payload)
		}
	})}
	go func() { _ = backend.Serve(tls.NewListener(listener, backend.TLSConfig)) }()
	t.Cleanup(func() { _ = backend.Close() })
	for _, name := range []string{"guard.go", ".traefik.yml"} {
		dir := filepath.Join(root, "src", guard.Module)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		data, err := installedGuard.ReadFile("ingressguard/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	config := fmt.Sprintf(`{"tls":{"certificates":[{"certFile":"/plugins-local/fixture.crt","keyFile":"/plugins-local/fixture.key"}]},"http":{"routers":{"fixed":{"rule":%q,"entryPoints":["websecure"],"tls":{},"middlewares":["guard"],"service":"noop@internal"}},"middlewares":{"guard":{"plugin":{"%s":{"host":%q,"generation":"fixture","key":%q,"routeDir":"/plugins-local/routes","certFile":"/plugins-local/fixture.crt","keyFile":"/plugins-local/fixture.key"}}}}}}`, "Host(`"+trialApp+"`)", guard.Module, trialApp, key)
	gw, err := testcontainers.Run(ctx, "traefik:"+TraefikVersion, tcnetwork.WithNetwork([]string{"guard-fixture"}, nw),
		testcontainers.WithMounts(testcontainers.BindMount(root, "/plugins-local")),
		testcontainers.WithCmd("--entrypoints.websecure.address=:443", "--providers.file.filename=/tmp/routes.json", ingressPluginArg),
		testcontainers.WithFiles(testcontainers.ContainerFile{Reader: strings.NewReader(config), ContainerFilePath: "/tmp/routes.json", FileMode: 0o644}))
	testcontainers.CleanupContainer(t, gw)
	if err != nil {
		t.Fatal(err)
	}
	ip, err := gw.ContainerIP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	newClient := func(h2 bool) *http.Client {
		transport := &http.Transport{ForceAttemptHTTP2: h2, DisableCompression: true, TLSClientConfig: &tls.Config{RootCAs: roots}, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(ip, "443"))
		}}
		t.Cleanup(transport.CloseIdleConnections)
		return &http.Client{Transport: transport, Timeout: 2 * time.Second}
	}
	h1, h2 := newClient(false), newClient(true)
	request := func(c *http.Client, method, encoding, op string, body io.Reader) (code, proto int, data []byte, err error) {
		r, err := http.NewRequestWithContext(ctx, method, "https://"+trialApp+"/", body)
		if err != nil {
			return 0, 0, nil, err
		}
		r.Header.Set("Accept-Encoding", encoding)
		if op != "" {
			nonce := "01234567890123456789012345678901"
			r.Header.Set(guard.OperationHeader, op)
			r.Header.Set(guard.NonceHeader, nonce+"."+guard.Sign(key, "request/"+op, nonce, trialApp, ""))
		}
		resp, err := c.Do(r)
		if err != nil {
			return 0, 0, nil, err
		}
		defer resp.Body.Close()
		data, err = io.ReadAll(resp.Body)
		return resp.StatusCode, resp.ProtoMajor, data, err
	}
	trialWait(t, ctx, "loaded guard witness", func(context.Context) error {
		if code, _, _, _ := request(h1, http.MethodGet, "identity", "drain-closed", nil); code != 204 {
			return fmt.Errorf("witness status %d", code)
		}
		return nil
	})
	dir := filepath.Join(root, "routes")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	active := filepath.Join(dir, "active.json")
	publish := func(t *testing.T, credential string) {
		t.Helper()
		target := guard.Target{Addr: listener.Addr().String(), Name: helper, CA: string(ca), Until: time.Now().Add(guard.RouteLifetime).UnixNano(), Credential: credential}
		target.Seal = target.Signature(key, trialApp, "active")
		body, err := json.Marshal(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(active, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for proto, c := range []*http.Client{h1, h2} {
		for _, encoding := range []string{"identity", "gzip"} {
			t.Run(fmt.Sprintf("http%d/%s", proto+1, encoding), func(t *testing.T) {
				publish(t, "")
				code, gotProto, data, err := request(c, http.MethodGet, encoding, "", nil)
				if err != nil || code != 200 || gotProto != proto+1 {
					t.Fatalf("stream did not complete: HTTP/%d %d, %d bytes, %v", gotProto, code, len(data), err)
				}
				if encoding == "gzip" {
					z, err := gzip.NewReader(bytes.NewReader(data))
					if err != nil {
						t.Fatal(err)
					}
					data, err = io.ReadAll(z)
					if err := errors.Join(err, z.Close()); err != nil {
						t.Fatal(err)
					}
				}
				if string(data) != payload {
					t.Fatalf("wrong payload length %d", len(data))
				}
			})
		}
	}
	t.Run("accepted-post-drains", func(t *testing.T) {
		publish(t, "")
		result := make(chan error, 1)
		go func() {
			code, _, data, err := request(h1, http.MethodPost, "identity", "", strings.NewReader("fixture post"))
			if err == nil && (code != 200 || string(data) != payload) {
				err = fmt.Errorf("POST response status %d or incomplete body", code)
			}
			result <- err
		}()
		select {
		case body := <-entered:
			if body != "fixture post" {
				t.Fatal("unexpected POST body")
			}
		case err := <-result:
			t.Fatalf("POST returned before reaching the backend: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		publish(t, nextCredential)
		if code, _, _, err := request(h1, http.MethodGet, "identity", "credential-active:"+helper+":"+nextCredential, nil); err != nil || code != 204 {
			t.Fatalf("new credential was not proven while the old POST was held: %d %v", code, err)
		}
		if err := os.Remove(active); err != nil {
			t.Fatal(err)
		}
		for _, op := range []string{"", "drain-closed"} {
			if code, _, _, err := request(h1, http.MethodGet, "identity", op, nil); err != nil || code != 503 {
				t.Fatalf("admission/drain proof before accepted POST completes: %d %v", code, err)
			}
		}
		close(release)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if code, _, _, err := request(h1, http.MethodGet, "identity", "drain-closed", nil); err != nil || code != 204 {
			t.Fatalf("drain proof after accepted POST completes: %d %v", code, err)
		}
	})
}

func trialCertificate(t *testing.T, dir string, extraNames ...string) ([]byte, *x509.CertPool) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(5), DNSNames: append([]string{trialApp, trialPanel}, extraNames...),
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true, IsCA: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	crt := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, "fixture.crt"), crt, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.key"), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), 0o600); err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(crt) {
		t.Fatal("cannot load fixture root")
	}
	return der, roots
}

func trialGraph(vip string, candidate bool) map[string]any {
	router := func(host, entry, svc string) map[string]any {
		r := map[string]any{"rule": "Host(`" + host + "`)", "entryPoints": []string{entry}, "service": svc, "middlewares": []string{"observe"}}
		if entry == "websecure" {
			r["tls"] = map[string]any{}
		}
		return r
	}
	backend := func(url string) any {
		return map[string]any{"loadBalancer": map[string]any{"servers": []map[string]string{{"url": url}}}}
	}
	routers := map[string]any{"panel": router(trialPanel, "websecure", "panel")}
	services := map[string]any{"panel": backend("http://fixture-trial-panel:8192")}
	mode := "legacy"
	if candidate {
		mode = "candidate"
		routers["app"] = router(trialApp, "websecure", "app")
		routers["plain"] = router(trialPlain, "web", "app")
		services["app"] = backend("http://" + net.JoinHostPort(vip, "8191"))
	}
	return map[string]any{
		"http": map[string]any{"routers": routers, "services": services, "middlewares": map[string]any{
			"observe": map[string]any{"headers": map[string]any{"customResponseHeaders": map[string]string{"X-Trial-Mode": mode}}},
		}},
		"tls": map[string]any{"certificates": []map[string]string{{"certFile": "/letsencrypt/fixture.crt", "keyFile": "/letsencrypt/fixture.key"}}},
	}
}

func checkTrialRoute(ctx context.Context, ip, host, port, marker, mode string, roots *x509.CertPool, leaf []byte) error {
	scheme := "http"
	if port == "443" {
		scheme = "https"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://"+host+"/", nil)
	if err != nil {
		return err
	}
	transport := &http.Transport{
		DisableKeepAlives: true, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(ip, port))
		},
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	wantHeader := mode
	if mode == "legacy" && host != trialPanel {
		wantHeader = ""
	}
	if err != nil || resp.StatusCode != 200 || !bytes.Contains(body, []byte("Name: "+marker+"\n")) || resp.Header.Get("X-Trial-Mode") != wantHeader {
		return fmt.Errorf("%s:%s status=%d mode=%q, want successful %s route", host, port, resp.StatusCode, resp.Header.Get("X-Trial-Mode"), mode)
	}
	if port == "443" && (resp.TLS == nil || !bytes.Equal(resp.TLS.PeerCertificates[0].Raw, leaf)) {
		return errors.New("gateway did not preserve fixture leaf certificate")
	}
	return nil
}

func trialWait(t *testing.T, ctx context.Context, state string, check func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		step, done := context.WithTimeout(ctx, 1500*time.Millisecond)
		err := check(step)
		done()
		if err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s: %v", state, err)
		case <-time.After(125 * time.Millisecond):
		}
	}
}

type trialWatchdog struct {
	cmd  *exec.Cmd
	done <-chan error
}

func startTrialWatchdog(t *testing.T, dir, epoch string, key [32]byte) trialWatchdog {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), self, "-test.run=^TestIngressGatewayTrialWatchdog$", "-test.v", "--", dir, epoch)
	cmd.Stdin = bytes.NewReader(key[:])
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	t.Logf("independent watchdog pid=%d", cmd.Process.Pid)
	return trialWatchdog{cmd: cmd, done: done}
}

func (w trialWatchdog) kill(t *testing.T) {
	t.Helper()
	if err := w.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := <-w.done; err == nil {
		t.Fatal("expected interrupted recovery actor")
	}
}

func (w trialWatchdog) ok(t *testing.T) {
	t.Helper()
	select {
	case err := <-w.done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("independent watchdog did not finish")
	}
}

func TestIngressGatewayTrialWatchdog(t *testing.T) {
	i := -1
	for j, arg := range os.Args {
		if arg == "--" {
			i = j
			break
		}
	}
	if i < 0 || len(os.Args) != i+3 {
		t.Skip("only the trial harness launches the independent process")
	}
	trialFixtureIP(t)
	var key [32]byte
	if _, err := io.ReadFull(os.Stdin, key[:]); err != nil {
		t.Fatal(err)
	}
	api, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	ctl, err := openIngressGatewayTrial(api, os.Args[i+1], key)
	if err != nil {
		t.Fatal(err)
	}
	if err := ctl.watch(t.Context(), os.Args[i+2]); err != nil {
		t.Fatal(err)
	}
}
