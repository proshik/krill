package server_test

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/client"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/traefik"
)

func diagnosticJournalFixture(t *testing.T) *traefik.InstalledIngressTrial {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ingress")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	key := [32]byte{42}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	seal, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte(`{"Epoch":"fixture-epoch","Phase":"confirmed","Installed":{"Host":"selected.example.test","Key":"fixture","Generation":"fixture-generation","GatewayTask":"fixture-task","App":{}}}`)
	for name, data := range map[string][]byte{"key": key[:], "trial": seal.Seal(nil, nil, plain, []byte("krill-ingress-trial-v1")), "transition.lock": nil} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	engine, err := client.NewClientWithOpts(client.WithHost("unix:///nonexistent-fixture.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	trial, err := traefik.OpenInstalledIngressTrial(engine, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	return trial
}

func TestLinkIngressDiagnosticsTransports(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI)
	ctx := t.Context()
	svc := api.NewService(e.q, nil, nil)
	svc.SetLink(e.link, nil)
	unavailable, cancel := context.WithCancel(ctx)
	cancel()
	report, err := svc.LinkIngressStatus(unavailable, api.Identity{Level: api.LevelOperator, Role: auth.RoleOwner, InstanceAdmin: true})
	if err != nil || report.Role != "unknown" || report.Client != nil || report.Relay != nil {
		t.Errorf("failed settings read reported as a known role: %+v, %v", report, err)
	}
	uid := mkUser(t, e.q, "ingress-operator@example.test")
	o, err := e.orgSvc.CreateOrg(ctx, uid, "Ingress Operator")
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: o.ID, UserID: uid})
	if err != nil {
		t.Fatal(err)
	}
	setRights := func(role string, admin bool) {
		t.Helper()
		if err := e.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: m.ID, Role: role}); err != nil {
			t.Fatal(err)
		}
		if err := e.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: uid, IsAdmin: admin}); err != nil {
			t.Fatal(err)
		}
	}
	setRights("admin", true)
	operator := issueAPIToken(t, e.q, uid, o.ID, api.LevelOperator)
	provision := issueAPIToken(t, e.q, uid, o.ID, api.LevelProvision)
	const route, tool = "/link/ingress", "krill_link_ingress_status"
	if err := e.link.SetRelay(ctx, "relay.example.test"); err != nil {
		t.Fatal(err)
	}
	peer, err := e.q.CreateLinkPeer(ctx, db.CreateLinkPeerParams{
		Name: "fixture-peer", CertSha256: "fixture-fingerprint", CertNotAfter: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.q.UpsertLinkIngressHost(ctx, db.UpsertLinkIngressHostParams{Host: "app.example.test", PeerID: peer.ID, AllowedIps: "192.0.2.0/24"}); err != nil {
		t.Fatal(err)
	}
	assertReport := func(env *linkEnv, call func(string, string) (string, bool), expected string) {
		t.Helper()
		rec := linkREST(env, operator, http.MethodGet, route, "")
		if rec.Code != 200 {
			t.Fatalf("REST ingress report: HTTP %d", rec.Code)
		}
		var got map[string]json.RawMessage
		var want map[string]json.RawMessage
		if json.Unmarshal(rec.Body.Bytes(), &got) != nil || json.Unmarshal([]byte(expected), &want) != nil || len(got) != len(want) {
			t.Fatalf("unexpected report shape: %s", rec.Body.String())
		}
		for k, v := range want {
			if string(got[k]) != string(v) {
				t.Errorf("%s: got %s; want %s", k, got[k], v)
			}
		}
		if text, failed := call(tool, `{}`); failed || text != strings.TrimSpace(rec.Body.String()) {
			t.Errorf("MCP did not return the REST ingress report: %s", text)
		}
	}
	stockCall := linkMCP(t, e, operator)
	for _, raw := range []string{`{"operation_id":"bad"}`, `{"operation_id":"00000000000000000000000000000001","operation_id":"00000000000000000000000000000002"}`, `{"operation_id":"00000000000000000000000000000001","path":"fixture-private"}`} {
		if w := linkREST(e, operator, "POST", route+"/start", raw); w.Code != 400 || strings.Contains(w.Body.String(), "fixture-private") {
			t.Errorf("invalid REST command: %d", w.Code)
		}
		if text, failed := stockCall("krill_link_ingress_start", raw); !failed || !strings.HasPrefix(text, "invalid:") || strings.Contains(text, "fixture-private") {
			t.Errorf("invalid MCP command: %q", text)
		}
	}
	assertReport(e, stockCall, fmt.Sprintf(`{"role":"relay","relay":{"reservations_state":"known","reservations":[{"host":"app.example.test","peer":"fixture-peer","peer_id":%d}],"peers":[{"name":"fixture-peer","peer_id":%d}]}}`, peer.ID, peer.ID))
	if err := e.link.SetClient(ctx); err != nil {
		t.Fatal(err)
	}
	installed := &linkEnv{h: server.InstalledIngressHTTP(e.pool, nil, &server.ClientIngressBackends{Link: e.link}, panel.Tokens{}, api.NewService(e.q, nil, nil))}
	installedCall := linkMCP(t, installed, operator)
	for _, call := range []func(string, string) (string, bool){stockCall, installedCall} {
		for _, malformed := range []string{`{"fixture-private-name":1}`, `null`, `[]`} {
			if text, failed := call(tool, malformed); !failed || text != "invalid: expected empty Link ingress arguments" {
				t.Errorf("malformed ingress arguments got %q", text)
			}
		}
	}
	wired := &linkEnv{h: server.InstalledIngressHTTP(e.pool, nil, &server.ClientIngressBackends{Link: e.link, Trial: diagnosticJournalFixture(t)}, panel.Tokens{}, api.NewService(e.q, nil, nil))}
	assertReport(wired, linkMCP(t, wired, operator), `{"role":"client","client":{"domain":"selected.example.test","gateway_phase":"confirmed","ownership_source":"journal","confirmation":{"source":"journal","freshness":"unknown"},"admission":{"state":"unknown","reason":"runtime_unavailable"}}}`)
	assertReport(installed, installedCall, `{"role":"client","client":{"gateway_phase":"unknown","ownership_source":"none","confirmation":{"source":"none","freshness":"unknown"},"admission":{"state":"unknown","reason":"journal_unavailable"}}}`)

	assertDenied := func(token string, env *linkEnv, call func(string, string) (string, bool)) {
		t.Helper()
		if w := linkREST(env, token, http.MethodGet, route, ""); w.Code != 403 {
			t.Errorf("ineligible token got REST HTTP %d, want 403", w.Code)
		}
		if text, failed := call(tool, `{}`); !failed || !strings.HasPrefix(text, "forbidden:") {
			t.Errorf("ineligible token could call MCP ingress diagnostics: %s", text)
		}
	}
	assertDenied(provision, e, linkMCP(t, e, provision))
	assertDenied(provision, installed, linkMCP(t, installed, provision))
	for _, rights := range []struct {
		role string
		root bool
	}{{"member", true}, {"admin", false}} {
		setRights(rights.role, rights.root)
		assertRoleRevokedPAT(t, e, operator, stockCall)
		assertRoleRevokedPAT(t, installed, operator, installedCall)
		operator = issueAPIToken(t, e.q, uid, o.ID, api.LevelOperator)
		stockCall = linkMCP(t, e, operator)
		installedCall = linkMCP(t, installed, operator)
		assertDenied(operator, e, stockCall)
		assertDenied(operator, installed, installedCall)
	}
	setRights("admin", true)
	if w := linkREST(installed, operator, http.MethodPost, route, `{}`); w.Code != 423 {
		t.Errorf("installed ingress diagnostic POST: HTTP %d, want 423", w.Code)
	}
	if w := linkREST(installed, operator, http.MethodGet, "/link", ""); w.Code != 404 {
		t.Errorf("installed router opened the general Link API: HTTP %d", w.Code)
	}
}
