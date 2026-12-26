package main

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/swarm"
	"github.com/docker/docker/client"

	"github.com/proshik/krill/internal/config"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/traefik"
)

func TestIngressStockReadinessWithPanelOff(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(panel.ProviderHeader) != "fixture" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintln(w, `{}`)
	}))
	defer ts.Close()
	if err := verifyStockProvider(t.Context(), ts.URL, "fixture", true); err != nil {
		t.Fatal(err)
	}
	if verifyStockProvider(t.Context(), ts.URL, "wrong", true) == nil || verifyStockProvider(t.Context(), ts.URL, "fixture", false) == nil {
		t.Fatal("empty response accepted for wrong credential or enabled panel")
	}
	if _, err := fetchIngressGraph(t.Context(), ts.URL, "fixture"); err == nil {
		t.Fatal("empty candidate graph accepted")
	}
}

func TestIngressPreparationRefusesNonLocalDockerBeforeStartup(t *testing.T) {
	logger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(logger) })
	t.Cleanup(func() { secret.Init("") })
	t.Setenv("KRILL_LINK_INGRESS_PREPARE_HOST", "app.example.test")
	t.Setenv("KRILL_DOCKER_HOST", "unix:///nonexistent/fixture.sock")
	t.Setenv("KRILL_DATABASE_URL", "postgres://fixture@127.0.0.1:1/fixture")
	t.Setenv("KRILL_ADMIN_EMAIL", "operator@example.test")
	t.Setenv("KRILL_ADMIN_PASSWORD", "fixture-password")
	t.Setenv("KRILL_SECRET_KEY", "fixture-key")
	t.Setenv("KRILL_LISTEN_ADDR", "invalid-fixture-address")
	if err := run(); err == nil || !strings.Contains(err.Error(), "ingress preparation requires") {
		t.Fatalf("preparation did not refuse before opening the listener: %v", err)
	}
}

func TestIngressManagerAllowsWorkersButNotAnotherManager(t *testing.T) {
	for _, role := range []string{"worker", "manager"} {
		t.Run(role, func(t *testing.T) {
			d := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/info"):
					_, _ = w.Write([]byte(`{"Swarm":{"LocalNodeState":"active","ControlAvailable":true,"Managers":1,"Nodes":2,"NodeID":"control","Cluster":{"ID":"cluster"}}}`))
				case strings.HasSuffix(r.URL.Path, "/nodes"):
					_, _ = w.Write([]byte(`[{"ID":"worker","Spec":{"Role":"` + role + `"}},{"ID":"control","Spec":{"Role":"manager","Availability":"active"},"Status":{"State":"ready"},"ManagerStatus":{"Leader":true}}]`))
				default:
					t.Error("unexpected Docker API route")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer d.Close()
			api, err := client.NewClientWithOpts(client.WithHost(d.URL), client.WithVersion("1.48"))
			if err != nil {
				t.Fatal(err)
			}
			defer api.Close()
			cluster, node, err := verifySingleIngressManager(t.Context(), api)
			if role == "worker" && (err != nil || cluster != "cluster" || node != "control") {
				t.Fatalf("worker membership prevented verifying the exact control plane: %v", err)
			}
			if role == "manager" && err == nil {
				t.Fatal("manager count did not agree with the live node inventory")
			}
		})
	}
}

func TestFixedIngressMountFreeReplacementPinsStockPlacement(t *testing.T) {
	var workerHasLabel atomic.Bool
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/nodes") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if workerHasLabel.Load() {
			_, _ = w.Write([]byte(`[{"ID":"manager","Spec":{"Labels":{"krill.place.42":"1"}}},{"ID":"worker","Spec":{"Labels":{"krill.place.42":"1"}}}]`))
		} else {
			_, _ = w.Write([]byte(`[{"ID":"manager","Spec":{"Labels":{"krill.place.42":"1"}}},{"ID":"worker"}]`))
		}
	}))
	defer engine.Close()
	api, err := client.NewClientWithOpts(client.WithHost(engine.URL), client.WithVersion("1.48"))
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	b := docker.IngressTask{AppID: 42, OrgID: 5, Port: 8080, NodeID: "manager", Network: "krill-org-5"}
	h := &fixedIngressHandoff{api: api}
	stock := []string{"node.labels.krill.place.42==1"}
	before := swarm.ServiceSpec{TaskTemplate: swarm.TaskSpec{ContainerSpec: &swarm.ContainerSpec{Image: "fixture:old", Labels: docker.IngressTaskLabels(b.OrgID, b.AppID, b.Port, "old-revision")}, Placement: &swarm.Placement{Constraints: stock}}}
	if !h.fixedManagerPlacement(t.Context(), before, b) {
		t.Fatal("stock placement on the sole labeled manager was refused")
	}
	j := traefik.InstalledIngressDeploy{ID: 7, Name: "standby", Image: "fixture:new"}
	next, standby, err := h.replacementSpecs(t.Context(), b, before, j, func(context.Context, int64, int64, int64, int32, docker.ServiceSpec) (map[string]string, error) {
		return docker.IngressTaskLabels(b.OrgID, b.AppID, b.Port, "fixture-revision"), nil
	})
	want := []string{stock[0], "node.id==manager"}
	if err != nil || !slices.Equal(next.TaskTemplate.Placement.Constraints, want) || !slices.Equal(standby.TaskTemplate.Placement.Constraints, want) ||
		!slices.Equal(before.TaskTemplate.Placement.Constraints, []string{stock[0]}) {
		t.Fatalf("replacement did not pin both specs without altering rollback: %v", err)
	}
	workerHasLabel.Store(true)
	if h.fixedManagerPlacement(t.Context(), before, b) {
		t.Fatal("placement also admits a worker")
	}
}

func TestFixedIngressRollbackSeparatesRegistryDigestFromLocalImageID(t *testing.T) {
	ref := "fixture/app@sha256:" + strings.Repeat("a", 64)
	local := "sha256:" + strings.Repeat("b", 64)
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/containers/restored/json") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"Id":"restored","State":{"Running":true},"Image":%q}`, local)
	}))
	defer engine.Close()
	api, err := client.NewClientWithOpts(client.WithHost(engine.URL), client.WithVersion("1.48"))
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	h := &fixedIngressHandoff{api: api}
	before := docker.IngressTask{Image: ref, Revision: "fixture-revision"}
	restored := before
	restored.ContainerID = "restored"
	if !h.matchesRestoredIngressReplica(t.Context(), before, restored, local) {
		t.Fatal("rollback rejected the digest reference of the restored predecessor")
	}
	if h.matchesRestoredIngressReplica(t.Context(), before, restored, "sha256:"+strings.Repeat("c", 64)) {
		t.Fatal("rollback accepted a different local image for the same task reference")
	}
	restored.Revision = "different-revision"
	if h.matchesRestoredIngressReplica(t.Context(), before, restored, local) {
		t.Fatal("rollback accepted a different revision for the same image")
	}
}

func TestFixedLegacyAppRefusesUnownedRoute(t *testing.T) {
	route := server.IngressLegacyApp{OrgID: 2, AppID: 3, Port: 8080, Domains: []traefik.Domain{{Host: "legacy.example.test", Exposed: true, TLS: true}}}
	networks := []swarm.NetworkAttachmentConfig{{Target: "owned-net"}}
	one := uint64(1)
	for _, name := range []string{"valid", "implicit VIP", "explicit DNSRR", "foreign VIP", "unexpected route", "gateway not attached"} {
		t.Run(name, func(t *testing.T) {
			svc := swarm.Service{ID: "owned-service", Spec: swarm.ServiceSpec{
				Annotations: swarm.Annotations{Name: "krill-3", Labels: traefik.AppLabels("krill-3", route.Domains, route.Port, "krill-org-2", nil)},
				Mode:        swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &one}}, TaskTemplate: swarm.TaskSpec{Networks: networks},
			}, Endpoint: swarm.Endpoint{Spec: swarm.EndpointSpec{Mode: swarm.ResolutionModeVIP}, VirtualIPs: []swarm.EndpointVirtualIP{{NetworkID: "owned-net", Addr: "10.1.2.3/24"}}}}
			gateway := networks
			switch name {
			case "implicit VIP":
				svc.Endpoint.Spec.Mode = ""
			case "explicit DNSRR":
				svc.Endpoint.Spec.Mode = swarm.ResolutionModeDNSRR
			case "foreign VIP":
				svc.Endpoint.VirtualIPs[0].NetworkID = "another-net"
			case "unexpected route":
				svc.Spec.Labels = maps.Clone(svc.Spec.Labels)
				svc.Spec.Labels["traefik.http.routers.foreign.rule"] = "Host(`foreign.example.test`)"
			case "gateway not attached":
				gateway = nil
			}
			app, err := fixedLegacyApp(route, svc, "owned-net", gateway)
			valid := name == "valid" || name == "implicit VIP"
			if !valid && err == nil {
				t.Fatal("renderer accepted an unattested legacy route")
			}
			if valid && (err != nil || len(app.Backends) != 1 || app.Backends[0].IP.String() != "10.1.2.3") {
				t.Fatalf("exact legacy VIP was not preserved: %v", err)
			}
		})
	}
}

func TestSingleIngressVolumeRejectsUnsafeMounts(t *testing.T) {
	for _, name := range []string{"valid", "anonymous", "bind", "custom-driver", "subpath", "other-destination", "multiwriter", "extra-port", "injected-secret"} {
		t.Run(name, func(t *testing.T) {
			one := uint64(1)
			c := &swarm.ContainerSpec{Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "fixture-data", Target: "/data"}}}
			s := swarm.ServiceSpec{Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &one}},
				TaskTemplate: swarm.TaskSpec{ContainerSpec: c, Networks: []swarm.NetworkAttachmentConfig{{Target: "org-overlay"}}}}
			switch name {
			case "anonymous":
				c.Mounts[0].Source = ""
			case "bind":
				c.Mounts[0].Type = mount.TypeBind
			case "custom-driver":
				c.Mounts[0].VolumeOptions = &mount.VolumeOptions{DriverConfig: &mount.Driver{Name: "nfs"}}
			case "subpath":
				c.Mounts[0].VolumeOptions = &mount.VolumeOptions{Subpath: "not-the-same-directory"}
			case "other-destination":
				c.Mounts[0].Target = "/var/lib"
			case "multiwriter":
				one = 2
			case "extra-port":
				s.EndpointSpec = &swarm.EndpointSpec{Ports: []swarm.PortConfig{{PublishedPort: 80}}}
			case "injected-secret":
				c.Secrets = []*swarm.SecretReference{{SecretID: "fixture"}}
			}
			want := ""
			if name == "valid" {
				want = "fixture-data"
			}
			if got := singleIngressVolume(s); got != want {
				t.Fatalf("volume = %q, want %q", got, want)
			}
		})
	}
}

func TestFixedIngressDeployAdmitsNamedVolumeWithACME(t *testing.T) {
	one := uint64(1)
	for _, tc := range []struct {
		name        string
		acme        *traefik.InstalledIngressACME
		mountType   mount.Type
		wantVolume  string
		wantRefusal bool
	}{
		{name: "public", acme: &traefik.InstalledIngressACME{LetsEncrypt: true}, mountType: mount.TypeVolume, wantVolume: "fixture-data"},
		{name: "private", acme: &traefik.InstalledIngressACME{Directory: "https://10.1.2.3/dir"}, mountType: mount.TypeVolume, wantVolume: "fixture-data"},
		{name: "preinstalled leaf", mountType: mount.TypeVolume, wantRefusal: true},
		{name: "public with bind mount", acme: &traefik.InstalledIngressACME{LetsEncrypt: true}, mountType: mount.TypeBind, wantRefusal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := swarm.ServiceSpec{
				Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &one}},
				TaskTemplate: swarm.TaskSpec{
					Networks:      []swarm.NetworkAttachmentConfig{{Target: "org-network-id"}},
					ContainerSpec: &swarm.ContainerSpec{Mounts: []mount.Mount{{Type: tc.mountType, Source: "fixture-data", Target: "/data"}}},
				},
			}
			volume, err := fixedIngressDeployVolume(t.Context(), spec, tc.acme, serialFixtureBinding(), inspectSerialFixtureNetwork)
			if volume != tc.wantVolume || (err != nil) != tc.wantRefusal {
				t.Fatalf("Deploy admission: volume=%q, err=%v; want volume=%q, refused=%v", volume, err, tc.wantVolume, tc.wantRefusal)
			}
		})
	}
}

func serialFixtureBinding() docker.IngressTask {
	return docker.IngressTask{OrgID: 1, AppID: 2, Network: "krill-org-1", NetworkID: "org-network-id"}
}

func inspectSerialFixtureNetwork(_ context.Context, id string, _ network.InspectOptions) (network.Inspect, error) {
	names := map[string]string{"org-network-id": "krill-org-1", "egress-network-id": "krill-egress-2", "foreign-network-id": "krill-egress-3", "other-org-id": "krill-org-1"}
	if name := names[id]; name != "" {
		return network.Inspect{ID: id, Name: name, Driver: "overlay", Scope: "swarm"}, nil
	}
	return network.Inspect{}, fmt.Errorf("unknown fixture network %q", id)
}

func TestFixedIngressDeployAttestsSerialNetworks(t *testing.T) {
	org := swarm.NetworkAttachmentConfig{Target: "org-network-id"}
	egress := swarm.NetworkAttachmentConfig{Target: "egress-network-id"}
	foreign := swarm.NetworkAttachmentConfig{Target: "foreign-network-id"}
	for _, tc := range []struct {
		name string
		nets []swarm.NetworkAttachmentConfig
		want string
	}{
		{"own egress", []swarm.NetworkAttachmentConfig{org, egress}, "fixture-data"},
		{"foreign egress", []swarm.NetworkAttachmentConfig{org, foreign}, ""},
		{"duplicate org", []swarm.NetworkAttachmentConfig{org, org}, ""},
		{"duplicate egress", []swarm.NetworkAttachmentConfig{egress, egress}, ""},
		{"wrong org ID", []swarm.NetworkAttachmentConfig{{Target: "other-org-id"}, egress}, ""},
		{"name is not a sealed ID", []swarm.NetworkAttachmentConfig{org, {Target: "krill-egress-2"}}, ""},
		{"foreign only", []swarm.NetworkAttachmentConfig{foreign}, ""},
		{"own egress without org", []swarm.NetworkAttachmentConfig{egress}, ""},
		{"extra attachment", []swarm.NetworkAttachmentConfig{org, egress, foreign}, ""},
		{"unexpected alias", []swarm.NetworkAttachmentConfig{org, {Target: egress.Target, Aliases: []string{"foreign.example.test"}}}, ""},
		{"unexpected driver option", []swarm.NetworkAttachmentConfig{org, {Target: egress.Target, DriverOpts: map[string]string{"unexpected": "value"}}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one := uint64(1)
			spec := swarm.ServiceSpec{Mode: swarm.ServiceMode{Replicated: &swarm.ReplicatedService{Replicas: &one}}, TaskTemplate: swarm.TaskSpec{
				Networks: tc.nets, ContainerSpec: &swarm.ContainerSpec{Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: "fixture-data", Target: "/data"}}},
			}}
			volume, err := fixedIngressDeployVolume(t.Context(), spec, &traefik.InstalledIngressACME{LetsEncrypt: true}, serialFixtureBinding(), inspectSerialFixtureNetwork)
			if volume != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("admission volume=%q, err=%v; want %q", volume, err, tc.want)
			}
		})
	}
}

func TestInstalledIngressLetsEncryptPolicy(t *testing.T) {
	t.Setenv("KRILL_DATABASE_URL", "postgres://fixture@127.0.0.1:1/fixture")
	t.Setenv("KRILL_ADMIN_EMAIL", "operator@example.test")
	t.Setenv("KRILL_ADMIN_PASSWORD", "fixture-password")
	for _, tc := range []struct {
		name, enabled, staging, directory, caFile, hours string
		wantEnabled                                      bool
		wantError                                        string
	}{
		{name: "unset keeps preinstalled leaf"},
		{name: "false keeps preinstalled leaf", enabled: "false"},
		{name: "stock staging is not an opt-in", staging: "true"},
		{name: "production with system trust", enabled: "true", wantEnabled: true},
		{name: "reject staging", enabled: "true", staging: "true", wantError: "does not support staging"},
		{name: "reject private directory", enabled: "true", directory: "https://10.1.2.3/dir", wantError: "cannot be combined"},
		{name: "reject public directory override", enabled: "true", directory: "https://ca.example.test/dir", wantError: "cannot be combined"},
		{name: "reject CA override", enabled: "true", caFile: "/nonexistent/roots.pem", wantError: "cannot be combined"},
		{name: "reject test duration", enabled: "true", hours: "1", wantError: "cannot be combined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KRILL_LINK_INGRESS_ACME_LETS_ENCRYPT", tc.enabled)
			t.Setenv("KRILL_ACME_STAGING", tc.staging)
			t.Setenv("KRILL_LINK_INGRESS_ACME_DIRECTORY", tc.directory)
			t.Setenv("KRILL_LINK_INGRESS_ACME_CA_FILE", tc.caFile)
			t.Setenv("KRILL_LINK_INGRESS_ACME_TEST_HOURS", tc.hours)
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			policy, err := installedIngressACME(cfg)
			if tc.wantError != "" {
				if policy != nil || err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected refusal containing %q, got %v", tc.wantError, err)
				}
				return
			}
			if err != nil || (policy != nil) != tc.wantEnabled {
				t.Fatalf("ACME enabled=%v, want %v (error: %v)", policy != nil, tc.wantEnabled, err)
			}
		})
	}
}

func TestIngressMaintenanceListenerDeniesOrdinaryActions(t *testing.T) {
	const candidate = "/_krill/gateway/ingress"
	h := ingressMaintenanceHandler([]byte(`{"legacy":true}`), []byte(`{"guarded":true}`), "test-provider-token")
	for _, tc := range []struct {
		method, path, token, forwarded string
		want                           int
		body                           string
	}{
		{"GET", panel.ProviderPath, "test-provider-token", "", 200, `{"legacy":true}`},
		{"GET", candidate, "test-provider-token", "", 200, `{"guarded":true}`},
		{"GET", candidate, "", "", 404, ""},
		{"GET", candidate, "test-provider-token", "present", 404, ""},
		{"POST", candidate, "test-provider-token", "", 404, ""},
		{"GET", "/login", "", "", 200, `action="/login"`},
		{"POST", "/login", "test-provider-token", "", 404, ""},
		{"POST", "/orgs/1/link/role", "test-provider-token", "", 404, ""},
		{"GET", "/api/v1/link", "test-provider-token", "", 404, ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.token != "" {
			req.Header.Set(panel.ProviderHeader, tc.token)
		}
		if tc.forwarded != "" {
			req.Header.Set(panel.ForwardedHeader, tc.forwarded)
		}
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		if resp.Code != tc.want || !strings.Contains(resp.Body.String(), tc.body) {
			t.Errorf("%s %s: status=%d, want %d and marker %q", tc.method, tc.path, resp.Code, tc.want, tc.body)
		}
	}
}
