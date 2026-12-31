//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/client"
	"github.com/moby/moby/api/types/container"
	mobynetwork "github.com/moby/moby/api/types/network"
	"github.com/proshik/krill/internal/traefik"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestDomainPathsTraefikFileProvider(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	const whoami = "traefik/whoami:v1.12.0"
	gateway := "traefik:" + traefik.TraefikVersion
	for _, image := range []string{whoami, gateway, testcontainers.ReaperDefaultImage} {
		if _, err := cli.ImageInspect(ctx, image); err != nil {
			t.Fatalf("required cached fixture image %s: %v", image, err)
		}
	}
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := nw.Remove(context.Background()); err != nil {
			t.Error(err)
		}
	})
	backend := func(name string) traefik.HTTPApp {
		t.Helper()
		c, err := testcontainers.Run(ctx, whoami, network.WithNetwork(nil, nw), testcontainers.WithConfigModifier(func(conf *container.Config) { conf.Hostname = name }))
		testcontainers.CleanupContainer(t, c)
		if err != nil {
			t.Fatal(err)
		}
		ip, err := c.ContainerIP(ctx)
		if err != nil {
			t.Fatal(err)
		}
		addr, err := netip.ParseAddr(ip)
		if err != nil {
			t.Fatal(err)
		}
		return traefik.HTTPApp{Name: name, ServiceID: name, NetworkID: nw.ID, Port: 80, Backends: []traefik.HTTPBackend{{ServiceID: name, NetworkID: nw.ID, Port: 80, IP: addr}}}
	}
	front, app := backend("frontend"), backend("application")
	const shared = "shared.example.test"
	const legacy = "redirect.example.test"
	front.Domains = []traefik.Domain{{Host: shared, Primary: true, Exposed: true}, {Host: legacy, RedirectToPrimary: true}}
	app.Domains = []traefik.Domain{{Host: shared, Exposed: true, Paths: []string{"/api"}}}
	start := func(apps []traefik.HTTPApp) string {
		t.Helper()
		graph, err := traefik.ClientHTTPGraph(apps, nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(graph)
		if err != nil {
			t.Fatal(err)
		}
		c, err := testcontainers.Run(ctx, gateway, network.WithNetwork(nil, nw), testcontainers.WithCmd("--entrypoints.web.address=:80", "--providers.file.filename=/fixture.yml"),
			testcontainers.WithFiles(testcontainers.ContainerFile{Reader: bytes.NewReader(raw), ContainerFilePath: "/fixture.yml", FileMode: 0o644}),
			testcontainers.WithExposedPorts("80/tcp"), testcontainers.WithHostConfigModifier(func(h *container.HostConfig) {
				h.PortBindings = mobynetwork.PortMap{mobynetwork.MustParsePort("80/tcp"): []mobynetwork.PortBinding{{HostIP: netip.MustParseAddr("127.0.0.1"), HostPort: "0"}}}
			}), testcontainers.WithWaitStrategy(wait.ForHTTP("/").WithPort("80/tcp").WithStatusCodeMatcher(func(code int) bool { return code == 404 })))
		testcontainers.CleanupContainer(t, c)
		if err != nil {
			t.Fatal(err)
		}
		port, err := c.MappedPort(ctx, "80/tcp")
		if err != nil {
			t.Fatal(err)
		}
		return "http://127.0.0.1:" + port.Port()
	}
	hc := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer hc.CloseIdleConnections()
	fetch := func(ep, host, path string) (int, string, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		payload, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(payload), resp.Header.Get("Location")
	}
	assertBackend := func(endpoint, path, want string) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for {
			code, body, _ := fetch(endpoint, shared, path)
			var payload struct {
				Hostname string `json:"hostname"`
			}
			if code == 200 && (json.Unmarshal([]byte(body), &payload) == nil && payload.Hostname == want || strings.HasPrefix(body, "Hostname: "+want+"\n")) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: expected backend %s, got HTTP %d %s", path, want, code, body)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	before := start([]traefik.HTTPApp{front, app})
	assertBackend(before, "/api", "application")
	assertBackend(before, "/api/v1", "application")
	assertBackend(before, "/apix", "frontend")
	assertBackend(before, "/", "frontend")
	const path = "/api/v1?tag=a%2Fb&n=42"
	if code, _, target := fetch(before, legacy, path); code != 301 || target != "http://"+shared+path {
		t.Fatalf("redirect: HTTP %d %q", code, target)
	}
	after := start([]traefik.HTTPApp{front})
	assertBackend(after, "/api/v1", "frontend")
}
