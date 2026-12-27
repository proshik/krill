package server_test

import (
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/selfupdate"
	"github.com/proshik/krill/internal/server"
)

func TestUpdateAPIRequiresLiveOperator(t *testing.T) {
	e := newLinkServer(t, "198.51.100.10", withLinkAPI, func(s *server.Server, e *linkEnv) {
		c := selfupdate.NewChecker("owner/repo", 0, false)
		s.SetInstanceUpdates(c, selfupdate.NewUpdater(nil, c, "owner/repo", false, nil), e.pool)
	})
	token, org := linkOperatorToken(t, e, "operator@example.test")
	user, err := e.q.GetUserByEmail(t.Context(), "operator@example.test")
	if err != nil {
		t.Fatal(err)
	}
	plain := issueAPIToken(t, e.q, user.ID, org, api.LevelWrite)
	const id = "f2402c11-0082-4182-ad87-20bda85f6ed1"
	const body = `{"id":"` + id + `","expected_tag":"v1.0.0"}`
	call := linkMCP(t, e, token)
	if r := linkREST(e, token, "GET", "/updates", ""); r.Code != 200 || !strings.Contains(r.Body.String(), `"current"`) {
		t.Fatalf("status: %d %s", r.Code, r.Body.String())
	}
	if text, bad := call("krill_update_status", `{}`); bad || !strings.Contains(text, `"current"`) {
		t.Fatal(text)
	}
	if r := linkREST(e, token, "GET", "/updates/operations/"+id, ""); r.Code != 404 {
		t.Fatalf("missing ID: %d", r.Code)
	}
	if r := linkREST(e, token, "POST", "/updates/install", body+`{}`); r.Code != 400 {
		t.Fatalf("trailing data: %d", r.Code)
	}
	for _, raw := range []string{
		`{}`,
		strings.Replace(body, `"id"`, `"ID"`, 1),
		strings.Replace(body, `"id"`, `"expected_tag":"v0.1.0","id"`, 1),
		strings.Replace(body, `"id"`, `"url":"private-fixture","id"`, 1),
		strings.Replace(body, id, "../other", 1),
		strings.Replace(body, "v1.0.0", "https://example.test", 1),
	} {
		if r := linkREST(e, token, "POST", "/updates/install", raw); r.Code != 400 || strings.Contains(r.Body.String(), "private-fixture") {
			t.Fatalf("invalid input: %d %s", r.Code, r.Body.String())
		}
		if text, bad := call("krill_update_install", raw); !bad || strings.Contains(text, "private-fixture") {
			t.Fatal(text)
		}
	}
	deny := func(token string, call func(string, string) (string, bool)) {
		t.Helper()
		for _, test := range []struct{ method, path, tool, raw string }{
			{"GET", "/updates", "status", `{}`},
			{"GET", "/updates/operations/" + id, "operation", `{"id":"` + id + `"}`},
			{"POST", "/updates/check", "check", `{}`},
			{"POST", "/updates/install", "install", body},
			{"POST", "/updates/rollback", "rollback", body},
		} {
			if r := linkREST(e, token, test.method, test.path, test.raw); r.Code != 403 {
				t.Errorf("%s: %d", test.path, r.Code)
			}
			if text, bad := call("krill_update_"+test.tool, test.raw); !bad || !strings.Contains(text, "forbidden") {
				t.Errorf("%s: %s", test.tool, text)
			}
		}
	}
	deny(plain, linkMCP(t, e, plain))
	if err := e.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: user.ID, IsAdmin: false}); err != nil {
		t.Fatal(err)
	}
	deny(token, call)
}
