//go:build integration

package server_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/traefik"
)

func TestDomainSettingsPromotionRetargetsRedirect(t *testing.T) {
	ctx := t.Context()
	eng := &settingsEngine{updates: map[string]map[string]string{}}
	h, q, orgs, _, _ := buildDeployServer(t, nil, eng)
	f := seedAPISuccessFixture(t, q, orgs)
	const alias, next = "old.example.test", "next.example.test"
	app, err := q.GetApplication(ctx, f.appID)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{app.Domain, alias, next} {
		if _, err := q.CreateDomain(ctx, db.CreateDomainParams{ApplicationID: app.ID, Host: host, IsPrimary: host == app.Domain, Exposed: host != alias}); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range []struct{ host, setting string }{{alias, "redirect_to_primary"}, {next, "primary"}} {
		before := getSettings(t, h, f.token, f.path, change.host)
		var saved api.DomainSettingsResult
		decodeInto(t, putSettings(h, f.token, f.path, domainBody(before, change.setting, true)), &saved)
		if !saved.Changed || saved.LabelSync != "requested" {
			t.Fatal(saved)
		}
	}

	// Give the pinned gateway the actual post-promotion service labels. Scope
	// discovery to this fixture, even if other tests use the same app ID.
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nw.Remove(context.Background()) })
	labels := eng.updates[docker.ServiceName(app.ID)]
	if labels == nil {
		t.Fatal("no service labels after promotion")
	}
	labels["krill.test"] = nw.Name
	backend, err := testcontainers.Run(ctx, "traefik/whoami:v1.12.0", network.WithNetwork(nil, nw), testcontainers.WithLabels(labels))
	testcontainers.CleanupContainer(t, backend)
	if err != nil {
		t.Fatal(err)
	}
	gw, err := testcontainers.Run(ctx, "traefik:"+traefik.TraefikVersion,
		network.WithNetwork(nil, nw),
		testcontainers.WithHostConfigModifier(func(hc *container.HostConfig) {
			hc.Binds = append(hc.Binds, "/var/run/docker.sock:/var/run/docker.sock:ro")
		}),
		testcontainers.WithCmd("--entrypoints.web.address=:80", "--providers.docker.exposedbydefault=false",
			"--providers.docker.constraints=Label(`krill.test`,`"+nw.Name+"`)"),
		testcontainers.WithExposedPorts("80/tcp"), testcontainers.WithWaitStrategy(wait.ForListeningPort("80/tcp")))
	testcontainers.CleanupContainer(t, gw)
	if err != nil {
		t.Fatal(err)
	}
	ep, err := gw.PortEndpoint(ctx, "80/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	const path = "/hook/v2?tag=a%2Fb&n=42"
	client := http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	deadline := time.Now().Add(15 * time.Second)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = alias
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || time.Now().After(deadline) {
			if resp.StatusCode != http.StatusMovedPermanently || resp.Header.Get("Location") != "http://"+next+path {
				t.Fatalf("GET %s%s: %d Location=%q", alias, path, resp.StatusCode, resp.Header.Get("Location"))
			}
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}
