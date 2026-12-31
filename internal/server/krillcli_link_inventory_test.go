package server_test

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
)

const inventoryRoute = "/link/inventory"
const inventoryTool = "krill_link_inventory"

func TestLinkInventoryPrivilegesAndModes(t *testing.T) {
	ctx := t.Context()
	e := newLinkServer(t, "", withLinkAPI)
	const email = "operator@example.test"
	token, org := linkOperatorToken(t, e, email)
	user, err := e.q.GetUserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	member, err := e.q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: org, UserID: user.ID})
	if err != nil {
		t.Fatal(err)
	}
	w := linkREST(e, token, "GET", inventoryRoute, "")
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("inventory: HTTP %d cache %q", w.Code, w.Header().Get("Cache-Control"))
	}
	run := buildCLI(t, t.TempDir())
	ts := httptest.NewServer(e.h)
	defer ts.Close()
	call := linkMCP(t, e, token)
	text, failed := call(inventoryTool, `{}`)
	cli := run(t, ts.URL, token, "", 0, "link", "inventory")
	want := map[string]any{"role": "off", "requirements": map[string]any{"client": "met", "relay": "advertise_unset"}}
	for _, raw := range []string{w.Body.String(), text, string(cli)} {
		var got map[string]any
		if failed || json.Unmarshal([]byte(raw), &got) != nil || !reflect.DeepEqual(got, want) {
			t.Fatal("off role must show requirements only on every transport")
		}
	}
	// A stored role that the runtime has not applied must not look like an
	// empty inventory. Permission checks still take precedence over this error.
	if err := e.q.SetLinkRoleClient(ctx); err != nil {
		t.Fatal(err)
	}
	w = linkREST(e, token, "GET", inventoryRoute, "")
	text, failed = call(inventoryTool, `{}`)
	if w.Code != 503 || !failed || !strings.HasPrefix(text, "unavailable:") {
		t.Fatal("inconsistent role did not fail closed")
	}
	run(t, ts.URL, token, "", 1, "link", "inventory")
	deny := func(tok string, invoke func(string, string) (string, bool)) {
		t.Helper()
		w := linkREST(e, tok, "GET", inventoryRoute, "")
		text, failed := invoke(inventoryTool, `{}`)
		if w.Code != 403 || !failed || !strings.HasPrefix(text, "forbidden:") {
			t.Fatalf("inventory must require both live privileges (HTTP %d)", w.Code)
		}
		run(t, ts.URL, tok, "", 6, "link", "inventory")
	}
	for _, level := range []api.Level{api.LevelRead, api.LevelWrite, api.LevelProvision} {
		tok := issueAPIToken(t, e.q, user.ID, org, level)
		deny(tok, linkMCP(t, e, tok))
	}
	for _, rights := range []struct {
		role  string
		admin bool
	}{{"member", true}, {"owner", false}} {
		if err := e.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: member.ID, Role: rights.role}); err != nil {
			t.Fatal(err)
		}
		if err := e.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: user.ID, IsAdmin: rights.admin}); err != nil {
			t.Fatal(err)
		}
		assertRoleRevokedPAT(t, e, token, call)
		token = issueAPIToken(t, e.q, user.ID, org, api.LevelOperator)
		call = linkMCP(t, e, token)
		deny(token, call)
	}
	if err := e.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: user.ID, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	fixed := &linkEnv{h: server.InstalledIngressHTTP(e.pool, nil, &server.ClientIngressBackends{Config: config.Config{AgentAPIEnabled: true}}, panel.Tokens{}, api.NewService(e.q, nil, nil))}
	if text, failed := linkMCP(t, fixed, token)(inventoryTool, `{}`); !failed || !strings.HasPrefix(text, "ingress_gateway_locked:") {
		t.Fatal("inventory should be locked on fixed ingress")
	}
	for _, env := range []*linkEnv{fixed, newLinkServer(t, "")} {
		ts := httptest.NewServer(env.h)
		defer ts.Close()
		run(t, ts.URL, token, "", 2, "link", "inventory")
	}
}
