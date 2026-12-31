package server_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/krillcli/cliconfig"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/selfupdate"
	"github.com/proshik/krill/internal/server"
)

type linkCLIRollbackGate struct {
	*fakeUpdateInstaller
	closed *atomic.Bool
}

func (g linkCLIRollbackGate) RollbackBinary(context.Context) selfupdate.RollbackBinary {
	if g.closed.Load() {
		return gateOlder
	}
	return gateOpen
}

func TestKrillCLILinkPTYRejectsIncompletePreviewAndUnknownAck(t *testing.T) {
	bin := linkControlsBinary(t)
	const canary = "fixture-canary"
	const who = `{"user_id":1,"org_id":2,"org_name":"fixture","role":"owner","level":"write","can_write":true}`
	const target = `{"id":10,"path":"team/prod/example"}`
	const app = `{"connected":false,"offered":[],"saved":["old.example.test:443"],"pending":false}`
	const relay = `{"role":"relay","link_host":"relay.example.test","destinations":["old.example.test:443"]}`
	for _, tc := range []struct {
		name, path, body string
		status           int
		app, afterPrompt bool
		exit, writes     int
	}{
		{"missing role snapshot", "/api/v1/link", `null`, 200, false, false, 1, 0},
		{"damaged second snapshot", "/api/v1/link", relay + `{}`, 200, false, true, 1, 0},
		{"identity server body", "/api/v1/whoami", canary, 502, true, false, 1, 0},
		{"identity missing org", "/api/v1/whoami", strings.Replace(who, `"org_id":2,`, "", 1), 200, true, false, 1, 0},
		{"app lookup redirect", "/api/v1/apps/10", "", 307, true, false, 1, 0},
		{"app lookup missing path", "/api/v1/apps/10", `{"id":10}`, 200, true, false, 1, 0},
		{"app snapshot missing saved", "/api/v1/apps/10/link", `{"connected":false,"offered":[],"pending":false}`, 200, true, false, 1, 0},
		{"ambiguous egress ack", "/api/v1/apps/10/egress", `{"pending":false,"pending":false}`, 200, true, true, 4, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes, hits, appReads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					writes.Add(1)
				}
				if r.URL.Path == "/api/v1/apps/10/link" {
					appReads.Add(1)
				}
				if r.URL.Path == tc.path && (hits.Add(1) > 1 || !tc.afterPrompt || r.Method != http.MethodGet) {
					if tc.status == 307 {
						w.Header().Set("Location", "/"+canary)
					}
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				response := map[string]string{"/api/v1/link": relay, "/api/v1/whoami": who, "/api/v1/apps/10": target, "/api/v1/apps/10/link": app}
				if value, ok := response[r.URL.Path]; ok && r.Method == http.MethodGet {
					_, _ = w.Write([]byte(value))
					return
				}
				t.Error("unexpected Link request")
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer srv.Close()
			home := linkControlsHome(t, map[string]cliconfig.Context{"fixture": {Server: srv.URL, Token: "fixture"}})
			args := []string{"--context", "fixture", "link", "set-destinations", "--clear"}
			if tc.app {
				args = []string{"--context", "fixture", "link", "app", "set-egress", "10", "--clear"}
			}
			prompted := false
			exit, out := linkCLIOnPTY(t, bin, home, "", func(string) bool { prompted = true; return true }, args...)
			if exit != tc.exit || prompted != tc.afterPrompt || int(writes.Load()) != tc.writes || hits.Load() == 0 || strings.Contains(out, canary) {
				t.Errorf("exit %d, prompt %t, writes %d, fixture hits %d; diagnostics must not expose response data", exit, prompted, writes.Load(), hits.Load())
			}
			if tc.writes == 1 && (appReads.Load() != 3 || !strings.Contains(out, "outcome unknown")) {
				t.Error("uncertain write did not perform exactly one read-back without retry")
			}
		})
	}
}

func TestKrillCLILinkMutations(t *testing.T) {
	bin := linkControlsBinary(t)
	var closed atomic.Bool
	e := newLinkServer(t, "198.51.100.10", withLinkAPI, func(s *server.Server, _ *linkEnv) {
		s.SetSelfUpdate(&fakeUpdateChecker{}, linkCLIRollbackGate{fakeUpdateInstaller: &fakeUpdateInstaller{}, closed: &closed})
	})
	ctx := t.Context()
	operator, orgID := linkOperatorToken(t, e, "operator@example.test")
	const appEmail = "app-owner@example.test"
	_, _, appOrg, app := egressOrg(t, e, appEmail)
	u, err := e.q.GetUserByEmail(ctx, appEmail)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := e.q.GetMembership(ctx, db.GetMembershipParams{UserID: u.ID, OrganizationID: appOrg})
	if err != nil {
		t.Fatal(err)
	}
	appToken := issueAPIToken(t, e.q, u.ID, appOrg, api.LevelWrite)
	ts := httptest.NewServer(e.h)
	defer ts.Close()
	home := linkControlsHome(t, map[string]cliconfig.Context{"op": {Server: ts.URL, Token: operator}, "app": {Server: ts.URL, Token: appToken}})
	approve := func(string) bool { return true }
	run := func(name string, reply func(string) bool, exit int, args ...string) string {
		t.Helper()
		all := append([]string{"--context", name, "link"}, args...)
		got, out := linkCLIOnPTY(t, bin, home, "", reply, all...)
		if got != exit {
			t.Fatalf("%v: exit %d, want %d: %s", args, got, exit, out)
		}
		return out
	}
	run("op", approve, 0, "set-role", "relay", "--link-host", "Relay.Example.Test.")
	row, err := e.link.Settings(ctx)
	if err != nil || row.Role != "relay" || row.LinkHost == nil || *row.LinkHost != "relay.example.test" {
		t.Fatal("CLI did not set the relay role and normalized host")
	}
	mcp := linkMCP(t, e, operator)
	if _, failed := mcp("krill_link_set_destinations", `{"destinations":["old.example.test:443"]}`); failed {
		t.Fatal("could not seed relay policy through MCP")
	}
	args := []string{"set-destinations", "--destination", "New.Example.Test:443", "--destination", "new.example.test:443"}
	run("op", func(prompt string) bool {
		return strings.Contains(prompt, `Current: ["old.example.test:443"]`) &&
			strings.Contains(prompt, `Complete replacement: ["new.example.test:443"]`) &&
			strings.Contains(prompt, `Remove: ["old.example.test:443"]`)
	}, 0, args...)
	current := func() []string {
		t.Helper()
		// This read also checks the route shared with stock REST and MCP.
		list, err := e.link.Destinations(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(list))
		for _, d := range list {
			got = append(got, d.String())
		}
		return got
	}
	if !slices.Equal(current(), []string{"new.example.test:443"}) {
		t.Fatal("canonical replacement did not persist")
	}
	out := run("op", func(string) bool {
		w := linkREST(e, operator, http.MethodPut, "/link/destinations", `{"destinations":["operator-edit.example.test:443"]}`)
		if w.Code != 200 {
			t.Error("could not create intervening edit")
		}
		return true
	}, 1, "set-destinations", "--clear")
	if !strings.Contains(out, "no write sent") || !slices.Equal(current(), []string{"operator-edit.example.test:443"}) {
		t.Fatal("confirmed clear overwrote an intervening edit")
	}
	run("op", approve, 0, "set-destinations", "--clear")
	if len(current()) != 0 {
		t.Fatal("explicit relay clear did not persist")
	}
	run("op", approve, 0, "remove-peer", "absent-peer")
	run("op", approve, 0, "set-role", "client")
	run("op", approve, 0, "unpair")
	run("op", approve, 0, "set-org-grants", "--org", i64(appOrg))
	if g := grants(t, e); !g[appOrg] || len(g) != 1 {
		t.Fatal("CLI did not persist the complete granted set")
	}
	closed.Store(true)
	run("op", approve, 3, "set-org-grants", "--org", i64(orgID))
	if g := grants(t, e); !g[appOrg] || g[orgID] {
		t.Fatal("rollback gate allowed a mixed removal/addition to apply partially")
	}
	appArgs := []string{"app", "set-egress", "bots/prod/notifier", "--clear"}
	run("app", approve, 3, appArgs...)
	closed.Store(false)
	if err := e.q.AddAppLinkDestination(ctx, db.AddAppLinkDestinationParams{ApplicationID: app, Host: "saved.example.test", Port: 443}); err != nil {
		t.Fatal(err)
	}
	run("app", func(preview string) bool {
		return strings.Contains(preview, fmt.Sprintf("id %d", app)) && strings.Contains(preview, `Remove: ["saved.example.test:443"]`) &&
			strings.Contains(preview, "immediately affect new connections") && strings.Contains(preview, "No deploy")
	}, 0, appArgs...)
	if len(savedDests(t, e, app)) != 0 {
		t.Fatal("explicit app clear did not persist")
	}
	var deployed int
	if err := e.pool.QueryRow(ctx, "SELECT count(*) FROM deployments WHERE application_id=$1", app).Scan(&deployed); err != nil || deployed != 0 {
		t.Fatal("app egress save queued a deploy or deployment state could not be checked")
	}
	if err := e.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: owner.ID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	run("app", approve, 6, appArgs...)
	if err := e.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: owner.ID, Role: "owner"}); err != nil {
		t.Fatal(err)
	}
	assertRoleRevokedPAT(t, e, appToken, nil)
	appToken = issueAPIToken(t, e.q, u.ID, appOrg, api.LevelWrite)
	home = linkControlsHome(t, map[string]cliconfig.Context{"op": {Server: ts.URL, Token: operator}, "app": {Server: ts.URL, Token: appToken}})
	closed.Store(true)
	run("op", approve, 0, "set-org-grants", "--clear")
	run("app", approve, 2, appArgs...)
	if len(grants(t, e)) != 0 {
		t.Fatal("closed rollback gate prevented grant revocation")
	}

	cfg := config.Config{AgentAPIEnabled: true}
	for _, h := range []http.Handler{
		server.InstalledIngressHTTP(e.pool, nil, &server.ClientIngressBackends{Config: cfg}, panel.Tokens{}, api.NewService(e.q, nil, nil)),
		server.IngressReturnHTTP(e.pool, cfg, api.NewService(e.q, nil, nil)),
	} {
		var writes atomic.Int32
		apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				writes.Add(1)
			}
			h.ServeHTTP(w, r)
		}))
		t.Cleanup(apiServer.Close)
		home := linkControlsHome(t, map[string]cliconfig.Context{"op": {Server: apiServer.URL, Token: operator}})
		exit, _ := linkCLIOnPTY(t, bin, home, "", approve, "--context", "op", "link", "set-role", "off")
		if exit != 2 || writes.Load() != 0 {
			t.Fatalf("restricted runtime: exit %d, mutation requests %d", exit, writes.Load())
		}
	}
}
