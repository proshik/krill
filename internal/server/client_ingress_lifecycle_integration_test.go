//go:build integration

package server_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/orgnet"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
	"github.com/proshik/krill/internal/traefik"
)

func TestClientIngressReplicaLifecycle(t *testing.T) {
	ctx, managerIP := ingressProviderFixture(t)
	remote, node := lifecycleWorker(t)
	workerDaemon, release, err := remote(ctx, node)
	providerMust(t, err)
	defer release()
	info, err := workerDaemon.Info(ctx)
	providerMust(t, err)
	if info.Swarm.NodeID != node || info.Swarm.ControlAvailable {
		t.Fatal("fixture TLS peer is not the selected Swarm worker")
	}
	workerImage, _, err := workerDaemon.ImageInspectWithRaw(ctx, "fixture-krill:local")
	providerMust(t, err)
	manager := ingressFixtureEngine(t)
	engine, err := docker.NewEngine("")
	providerMust(t, err)
	engine.(interface {
		SetRemoteClientProvider(docker.RemoteClientProvider)
	}).SetRemoteClientProvider(remote)

	secret.Init("disposable lifecycle issuer and release key")
	defer secret.Init("")
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	user, err := q.CreateUser(ctx, db.CreateUserParams{Email: "lifecycle@example.test", PasswordHash: "fixture"})
	providerMust(t, err)
	orgs := org.NewService(q)
	o, err := orgs.CreateOrg(ctx, user.ID, "Lifecycle fixture")
	providerMust(t, err)
	project, err := orgs.CreateProject(ctx, o.ID, "Lifecycle", "")
	providerMust(t, err)
	env, err := orgs.CreateEnvironment(ctx, project.ID, "Lifecycle")
	providerMust(t, err)
	network := orgnet.Name(o.ID)
	_, err = engine.NetworkEnsure(ctx, network)
	providerMust(t, err)
	providerMust(t, q.SetOrganizationNetwork(ctx, db.SetOrganizationNetworkParams{ID: o.ID, NetworkName: network}))
	const host = "lifecycle.example.test"
	createApp := func(name string, port, count int32, marker string) db.Application {
		t.Helper()
		a, err := q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: env.ID, Name: name, Domain: name + ".example.test",
			SourceType: "dockerfile", GitBranch: "fixture", Port: port, EnvText: lifecycleEnv(port, marker)})
		providerMust(t, err)
		_, err = q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: a.ID, Host: host, Tls: true, Exposed: true, ViaRelay: true, Paths: "/" + name})
		providerMust(t, err)
		providerMust(t, q.UpdateApplicationAdvanced(ctx, db.UpdateApplicationAdvancedParams{ID: a.ID, Replicas: count, RestartCondition: "any"}))
		providerMust(t, q.SetApplicationPlacement(ctx, db.SetApplicationPlacementParams{ID: a.ID, PlacementMode: "pin", PlacementNodes: node}))
		return a
	}
	app, sibling := createApp("target", 8191, 2, "v1"), createApp("sibling", 8193, 1, "sibling")
	linkSvc := link.NewService(pool, hostshare.NewStore(pool), link.Config{ListenAddr: ":8080", LinkListenAddr: "127.0.0.1:19444"})
	defer linkSvc.Close()
	providerMust(t, linkSvc.Start(ctx))
	providerMust(t, linkSvc.SetClient(ctx))

	gatewayLeaf := lifecycleGatewayLeaf(t)
	authority, err := link.NewIngressHelperAuthority(gatewayLeaf.CertPEM)
	providerMust(t, err)
	pub, err := traefik.NewIngressSnapshotPublisher(host)
	providerMust(t, err)
	inventory := docker.NewIngressWorker(manager, remote)
	managerInfo, err := manager.Info(ctx)
	providerMust(t, err)
	prep, err := link.NewIngressReplicaPreparation(linkSvc.Store(), host, managerInfo.Swarm.Cluster.ID, managerInfo.Swarm.NodeID)
	providerMust(t, err)
	owner, err := link.NewIngressReplicaOwner(prep, inventory, authority, pub, workerImage.ID)
	providerMust(t, err)
	hub := deploy.NewLogHub()
	builder := &releaseFixtureBuilder{cli: manager, images: map[string]string{"fixture": "fixture-app:local"}}
	d := deploy.New(engine, builder, deploy.NewDBStore(q, pool), hub, network)
	d.SetResourceDefaults(64<<20, 100000000)
	srv := server.New(config.Config{}, auth.NewService(q), orgs, q, d, engine, hub, nil)
	providerSecret, err := panel.EnsureSecret(ctx, q)
	providerMust(t, err)
	tokens := panel.DeriveTokens(providerSecret)
	srv.SetPanelGateway(tokens, "http://127.0.0.1:8080", nil)
	providerMust(t, os.Mkdir("/lab/product-plugins/lifecycle-tls", 0700))
	providerMust(t, os.WriteFile("/lab/product-plugins/lifecycle-tls/gateway.pem", []byte(gatewayLeaf.CertPEM), 0600))
	providerMust(t, os.WriteFile("/lab/product-plugins/lifecycle-tls/gateway.key", []byte(gatewayLeaf.KeyPEM), 0600))
	providerMust(t, srv.SetClientIngressPublisher(pool, pub, &server.ClientIngressBackends{
		Owner: owner, GatewayCertFile: "/plugins-local/lifecycle-tls/gateway.pem", GatewayKeyFile: "/plugins-local/lifecycle-tls/gateway.key",
	}))
	router := srv.Router()
	poll := func(token string) int {
		r := httptest.NewRequestWithContext(ctx, http.MethodGet, panel.ProviderPath, nil)
		if token != "" {
			r.Header.Set(panel.ProviderHeader, token)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w.Code
	}
	ownerCtx, cancelOwner := context.WithCancel(ctx)
	ownerDone := make(chan struct{})
	go func() { defer close(ownerDone); owner.Run(ownerCtx) }()
	defer func() { cancelOwner(); <-ownerDone }()
	d.Start(ctx)
	defer d.Stop()
	actions := api.NewService(q, engine, d)
	identity := api.Identity{OrgID: o.ID, UserID: user.ID, Level: api.LevelWrite, Role: auth.RoleOwner}
	ref := strconv.FormatInt(app.ID, 10)
	waitDeploy := func(id int64) {
		t.Helper()
		waitIngressFixture(t, ctx, "successful product deployment", func() bool {
			row, err := q.GetDeployment(ctx, id)
			providerMust(t, err)
			if row.Status == "error" {
				t.Fatalf("deployment %d failed: %s\n%s", id, row.ErrorMessage, row.Log)
			}
			return row.Status == "done"
		})
	}
	start := func(ref string) int64 {
		t.Helper()
		r, err := actions.Reload(ctx, identity, ref)
		providerMust(t, err)
		if r.Action != "deploy" || r.DeploymentID == 0 {
			t.Fatalf("Start did not queue a product deployment: %+v", r)
		}
		waitDeploy(r.DeploymentID)
		return r.DeploymentID
	}
	if poll("") != http.StatusNotFound || poll(tokens.Provider) != http.StatusInternalServerError {
		t.Fatal("publisher admitted an unauthenticated or ungranted fixture")
	}
	providerMust(t, linkSvc.SetGrant(ctx, o.ID, true))
	firstID := start(ref)
	start(strconv.FormatInt(sibling.ID, 10))

	ca, err := link.NewCA(time.Now())
	providerMust(t, err)
	front, err := link.IssueServer(ca, host, time.Now())
	providerMust(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(ca.CertPEM)) {
		t.Fatal("invalid fixture frontend CA")
	}
	var holdGraph atomic.Bool
	endpoint := "http://" + serveIngressFixture(t, managerIP, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if holdGraph.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			w.WriteHeader(rec.Code)
			return
		}
		var graph map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &graph); err != nil {
			t.Error("publisher did not return JSON")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		graph["tls"] = map[string]any{"certificates": []map[string]string{{"certFile": front.CertPEM, "keyFile": front.KeyPEM}}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(graph)
	})) + panel.ProviderPath
	args := []string{"service", "create", "--quiet", "--detach=true", "--no-resolve-image", "--name", "fixture-publisher-gateway",
		"--constraint", "node.role==manager", "--network", network, "--publish", "mode=host,target=443,published=443",
		"--mount", "type=bind,src=/lab/product-plugins,dst=/plugins-local,readonly", "traefik:" + traefik.TraefikVersion}
	gateway := ingressDocker(t, ctx, append(args, traefik.IngressProviderArgs(endpoint, panel.ProviderHeader, tokens.Provider)...)...)
	transport := &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, "127.0.0.1:443")
		}}
	defer transport.CloseIdleConnections()
	frontend := &http.Client{Transport: transport, Timeout: time.Second}
	request := func(path string) (int, string, error) {
		r, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+path, nil)
		if err != nil {
			return 0, "", err
		}
		resp, err := frontend.Do(r)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		if resp.ProtoMajor != 2 {
			t.Errorf("frontend protocol = %s, want HTTP/2", resp.Proto)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, strings.TrimSpace(string(body)), err
	}
	observe := func() (string, string, error) {
		probe, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		return pub.Observe(probe, manager, gateway, "127.0.0.1:443", host, endpoint, panel.ProviderHeader, tokens.Provider, roots)
	}
	awaitRoutes := func(id int64, port uint16, marker, route string, count int) []link.IngressHelperEndpoint {
		t.Helper()
		seen := map[string]bool{}
		var endpoints []link.IngressHelperEndpoint
		var last string
		defer func() { t.Logf("%s last probe: %s", route, last) }()
		waitIngressFixture(t, ctx, fmt.Sprintf("%d live worker backends on %s port %d", count, route, port), func() bool {
			status, body, reqErr := request(route)
			var readErr error
			endpoints, readErr = owner.Endpoints(o.ID, id)
			last = fmt.Sprintf("status=%d body=%q endpoints=%d request=%v owner=%v", status, body, len(endpoints), reqErr, readErr)
			if readErr != nil || len(endpoints) != count || reqErr != nil || status != http.StatusOK {
				return false
			}
			for _, ep := range endpoints {
				b := ep.Binding
				if b.NodeID != node || b.OrgID != o.ID || b.AppID != id || b.Port != port || ep.ServerName == "" {
					t.Fatalf("wrong observed endpoint on %s: %+v", route, b)
				}
				if body == fmt.Sprintf("%s %d %s", marker, port, b.ContainerID[:12]) {
					seen[b.ContainerID] = true
				}
			}
			return len(seen) == count
		})
		return endpoints
	}
	helperIDs := func(endpoints []link.IngressHelperEndpoint) []string {
		t.Helper()
		var ids []string
		for _, ep := range endpoints {
			b := ep.Binding
			items, err := workerDaemon.ContainerList(ctx, container.ListOptions{All: true,
				Filters: filters.NewArgs(filters.Arg("label", "krill.ingress.helper.task="+b.TaskID))})
			providerMust(t, err)
			if len(items) != 1 || items[0].State != "running" {
				t.Fatalf("task %s did not have exactly one running owner helper", b.TaskID)
			}
			c, err := workerDaemon.ContainerInspect(ctx, items[0].ID)
			providerMust(t, err)
			if c.HostConfig.NetworkMode != "container:"+container.NetworkMode(b.ContainerID) {
				t.Fatal("helper did not share its exact app task network namespace")
			}
			ids = append(ids, c.ID)
		}
		return ids
	}
	awaitRemoved := func(ids []string) {
		t.Helper()
		waitIngressFixture(t, ctx, "exact retired helper IDs removed", func() bool {
			for _, id := range ids {
				if _, err := workerDaemon.ContainerInspect(ctx, id); !errdefs.IsNotFound(err) {
					providerMust(t, err)
					return false
				}
			}
			return true
		})
	}
	first := awaitRoutes(app.ID, 8191, "v1", "/target", 2)
	firstHelpers := helperIDs(first)
	other := awaitRoutes(sibling.ID, 8193, "sibling", "/sibling", 1)
	otherHelpers := helperIDs(other)
	var servingTask, generation string
	waitGeneration := func(previous string) (string, string) {
		t.Helper()
		var task, gen string
		var probeErr error
		defer func() { t.Logf("last serving observation: %v", probeErr) }()
		waitIngressFixture(t, ctx, "proof on the serving gateway", func() bool {
			task, gen, probeErr = observe()
			return probeErr == nil && task != "" && gen != "" && gen != previous
		})
		return task, gen
	}
	servingTask, generation = waitGeneration("")
	if status, _, err := request("/"); err != nil || status != http.StatusNotFound {
		t.Fatalf("unsigned request opened a route on the probe-only path: status=%d err=%v", status, err)
	}
	t.Log("PASS Start: both exact worker replicas and sibling served HTTP/2; signed witness worked with path-only routes on :443")

	_, err = pool.Exec(ctx, "UPDATE applications SET port=$2, env_text=$3 WHERE id=$1", app.ID, 8192, lifecycleEnv(8192, "v2"))
	providerMust(t, err)
	if saved := awaitRoutes(app.ID, 8191, "v1", "/target", 2); !slices.Equal(saved, first) {
		t.Fatal("editing the saved port retargeted a live helper")
	}
	if task, gen, err := observe(); err != nil || task != servingTask || gen != generation {
		t.Fatalf("an unapplied port changed the serving generation: %v", err)
	}
	t.Log("PASS saved 8192 did not change applied 8191, the two endpoint identities or the generation")

	rollout, err := actions.Deploy(ctx, identity, ref, "")
	providerMust(t, err)
	waitDeploy(rollout.DeploymentID)
	second := awaitRoutes(app.ID, 8192, "v2", "/target", 2)
	secondHelpers := helperIDs(second)
	awaitRemoved(firstHelpers)
	rollback, err := d.EnqueueRollback(ctx, app.ID, firstID)
	providerMust(t, err)
	waitDeploy(rollback)
	third := awaitRoutes(app.ID, 8191, "v1", "/target", 2)
	assertDistinctLifecycleBindings(t, first, second, third)
	awaitRemoved(secondHelpers)
	t.Log("PASS product rollout applied 8192 and product rollback restored 8191; replaced task/helper epochs retired")

	thirdHelpers := helperIDs(third)
	providerMust(t, actions.Stop(ctx, identity, ref))
	waitIngressFixture(t, ctx, "target HTTP route removed after product Stop", func() bool {
		status, _, err := request("/target")
		return err == nil && status == http.StatusNotFound
	})
	awaitRemoved(thirdHelpers)
	if after := awaitRoutes(sibling.ID, 8193, "sibling", "/sibling", 1); !slices.Equal(after, other) || !slices.Equal(helperIDs(after), otherHelpers) {
		t.Fatal("Stop replaced or withdrew the independent worker app")
	}
	task, stopGeneration := waitGeneration(generation)
	if task != servingTask {
		t.Fatal("Stop replaced the serving gateway task")
	}
	t.Log("PASS product Stop: target refused with 404, exact target helpers removed, independent route and helper unchanged")

	providerMust(t, linkSvc.SetGrant(ctx, o.ID, false))
	waitIngressFixture(t, ctx, "persisted grant withdrawal invalidates provider admission", func() bool {
		_, _, err := observe()
		return poll(tokens.Provider) == http.StatusInternalServerError && err != nil
	})
	awaitRemoved(otherHelpers)
	waitIngressFixture(t, ctx, "retained Traefik graph refuses the retired helper", func() bool {
		status, _, err := request("/sibling")
		return err == nil && status == http.StatusBadGateway
	})
	b := other[0].Binding
	still, err := workerDaemon.ContainerInspect(ctx, b.ContainerID)
	providerMust(t, err)
	if !still.State.Running || still.State.StartedAt != b.StartedAt {
		t.Fatal("retirement evidence came from stopping the app rather than the helper")
	}
	holdGraph.Store(true)
	providerMust(t, linkSvc.SetGrant(ctx, o.ID, true))
	var renewed []link.IngressHelperEndpoint
	waitIngressFixture(t, ctx, "fresh owner epoch after restoring the grant", func() bool {
		renewed, err = owner.Endpoints(o.ID, sibling.ID)
		return err == nil && len(renewed) == 1
	})
	if renewed[0].Binding != b || renewed[0].ServerName == other[0].ServerName || slices.Equal(helperIDs(renewed), otherHelpers) {
		t.Fatal("grant restoration did not create a fresh helper on the surviving task and locator")
	}
	if status, _, err := request("/sibling"); err != nil || status != http.StatusInternalServerError {
		t.Fatalf("stale graph did not refuse the fresh identity: status=%d err=%v", status, err)
	}
	gateContainers, err := manager.ContainerList(ctx, container.ListOptions{Filters: filters.NewArgs(filters.Arg("label", "com.docker.swarm.service.id="+gateway))})
	providerMust(t, err)
	if len(gateContainers) != 1 {
		t.Fatal("fixture lost the original serving gateway")
	}
	mismatch := "certificate is valid for " + renewed[0].ServerName + ", not " + other[0].ServerName
	waitIngressFixture(t, ctx, "Traefik reports the exact stale transport SAN mismatch", func() bool {
		probe, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		r, err := manager.ContainerLogs(probe, gateContainers[0].ID, container.LogsOptions{ShowStdout: true, ShowStderr: true, Tail: "30"})
		providerMust(t, err)
		defer r.Close()
		body, err := io.ReadAll(io.LimitReader(r, 64<<10))
		providerMust(t, err)
		return strings.Contains(string(body), mismatch)
	})
	t.Logf("stale graph TLS refusal: %s", mismatch)
	holdGraph.Store(false)
	awaitRoutes(sibling.ID, 8193, "sibling", "/sibling", 1)
	if task, _ := waitGeneration(stopGeneration); task != servingTask {
		t.Fatal("grant restoration changed the gateway task")
	}
	t.Log("PASS DB grant loss: app stayed running, old helper removed, retained graph refused old and new epochs until fresh publication")
}

func lifecycleEnv(port int32, marker string) string {
	return fmt.Sprintf("FIXTURE_APP_PORT=%d\nFIXTURE_APP_MARKER=%s", port, marker)
}

func lifecycleWorker(t *testing.T) (docker.RemoteClientProvider, string) {
	t.Helper()
	ip, node := os.Getenv("KRILL_FIXTURE_WORKER_IP"), os.Getenv("KRILL_FIXTURE_WORKER_ID")
	if addr := net.ParseIP(ip); !addr.IsPrivate() || ip == os.Getenv("KRILL_FIXTURE_IP") || node == "" {
		t.Fatal("fixture requires a verified private worker namespace")
	}
	ca, err := os.ReadFile("/lab/worker-tls/ca.pem")
	providerMust(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("invalid fixture worker CA")
	}
	cert, err := tls.LoadX509KeyPair("/lab/worker-tls/cert.pem", "/lab/worker-tls/key.pem")
	providerMust(t, err)
	dialer := tls.Dialer{Config: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{cert}, ServerName: "fixture-worker", MinVersion: tls.VersionTLS12}}
	return func(_ context.Context, want string) (*dockerclient.Client, func() error, error) {
		if want != node {
			return nil, nil, fmt.Errorf("unexpected fixture worker node")
		}
		cli, err := docker.NewRemoteClient(func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip, "2376"))
		})
		if err != nil {
			return nil, nil, err
		}
		return cli, cli.Close, nil
	}, node
}

func lifecycleGatewayLeaf(t *testing.T) link.KeyPair {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	providerMust(t, err)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
	providerMust(t, err)
	private, err := x509.MarshalECPrivateKey(key)
	providerMust(t, err)
	return link.KeyPair{CertPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		KeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: private}))}
}

func assertDistinctLifecycleBindings(t *testing.T, versions ...[]link.IngressHelperEndpoint) {
	t.Helper()
	tasks, epochs := map[string]bool{}, map[string]bool{}
	for _, v := range versions {
		for _, ep := range v {
			if tasks[ep.Binding.TaskID] || epochs[ep.ServerName] {
				t.Fatal("replica replacement reused a task or a serving helper identity")
			}
			tasks[ep.Binding.TaskID], epochs[ep.ServerName] = true, true
		}
	}
}
