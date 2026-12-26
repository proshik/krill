package server_test

import (
	"context"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/server"
)

func TestIngressHeldOperator(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI)
	uid := mkUser(t, e.q, "held@example.test")
	org, err := e.orgSvc.CreateOrg(t.Context(), uid, "held")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	operator := issueAPIToken(t, e.q, uid, org.ID, api.LevelOperator)
	deploy := issueAPIToken(t, e.q, uid, org.ID, api.LevelWrite)
	svc := api.NewService(e.q, nil, nil)
	calls := 0
	svc.SetIngressLifecycle(func(_ context.Context, _ api.Identity, verb string, in api.IngressCommand) (api.IngressResult, error) {
		calls++
		if verb != "operation" && verb != "return" {
			t.Errorf("held runtime allowed %s", verb)
		}
		return api.IngressResult{Head: "fixture", Accepted: verb == "return"}, nil
	})
	held := &linkEnv{h: server.IngressReturnHTTP(e.pool, config.Config{AgentAPIEnabled: true}, svc)}
	call := linkMCP(t, held, operator)
	const base = "/link/ingress/"
	const body = `{"operation_id":"00000000000000000000000000000001","attempt":2}`
	if w := linkREST(held, operator, "GET", base+"operations/current", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "fixture") {
		t.Fatalf("read: %d", w.Code)
	}
	if w := linkREST(held, operator, "POST", base+"return", body); w.Code != 202 {
		t.Fatalf("return: %d", w.Code)
	}
	if text, failed := call("krill_link_ingress_return", body); failed || !strings.Contains(text, "fixture") {
		t.Fatalf("MCP: %s", text)
	}
	for _, path := range []string{base + "confirm", base + "start", "/apps/1/env", "/apps/1/deploy"} {
		if w := linkREST(held, operator, "POST", path, body); w.Code != 423 {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
	before := calls
	writeCall := linkMCP(t, held, deploy)
	for _, tc := range []struct{ method, path, verb, args string }{
		{"GET", "operations/current", "operation", `{"operation_id":"current"}`},
		{"POST", "return", "return", body},
	} {
		if w := linkREST(held, deploy, tc.method, base+tc.path, tc.args); w.Code != 403 {
			t.Errorf("write token %s: %d", tc.verb, w.Code)
		}
		if text, failed := writeCall("krill_link_ingress_"+tc.verb, tc.args); !failed || !strings.HasPrefix(text, "forbidden:") {
			t.Errorf("write token MCP %s: %s", tc.verb, text)
		}
	}
	if w := linkREST(held, deploy, "POST", base+"return", strings.Repeat("x", 4097)); w.Code != 403 {
		t.Errorf("read oversized body before denying write token: %d", w.Code)
	}
	if calls != before {
		t.Fatal("write token reached the controller")
	}
	if err := e.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: uid, IsAdmin: false}); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{deploy, operator} {
		if w := linkREST(held, token, "POST", base+"return", body); w.Code != 403 {
			t.Errorf("return: %d", w.Code)
		}
	}
	if text, failed := call("krill_link_ingress_return", body); !failed || !strings.HasPrefix(text, "forbidden:") {
		t.Errorf("demoted operator: %s", text)
	}
}
