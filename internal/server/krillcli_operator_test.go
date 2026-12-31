package server_test

import (
	"encoding/json"
	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/selfupdate"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/statebackup"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestKrillCLISurfaceOperatorReads(t *testing.T) {
	run := buildCLI(t, t.TempDir())
	e := newLinkServer(t, "192.0.2.10", func(s *server.Server, e *linkEnv) {
		c := selfupdate.NewChecker("owner/repo", 0, false)
		s.SetInstanceUpdates(c, selfupdate.NewUpdater(nil, c, "owner/repo", false, nil), e.pool)
		s.SetStateBackup(statebackup.New(e.pool, nil, statebackup.NewDBStore(e.q), "", false), true)
	}, withLinkAPI)
	ts := httptest.NewServer(e.h)
	defer ts.Close()
	const email = "instance@example.test"
	base, cookie, orgID := nodesOrg(t, e.q, e.orgSvc, email, "Surface")
	user, err := e.q.GetUserByEmail(t.Context(), email)
	if err != nil {
		t.Fatal(err)
	}
	member, err := e.q.GetMembership(t.Context(), db.GetMembershipParams{OrganizationID: orgID, UserID: user.ID})
	if err != nil {
		t.Fatal(err)
	}
	operator := issueAPIToken(t, e.q, user.ID, orgID, api.LevelOperator)
	call := linkMCP(t, e, operator)
	reads := []struct{ page, route, tool, cmd, field string }{
		{"/updates", "/updates", "krill_update_status", "update status", "current"},
		{"/krill-backups", "/state-backup", "krill_state_backup_overview", "state-backup status", "ready"},
		{"/link", "/link/ingress", "krill_link_ingress_status", "link ingress status", "role"},
	}
	for _, op := range reads {
		w := linkREST(e, operator, "GET", op.route, "")
		text, failed := call(op.tool, `{}`)
		cli := run(t, ts.URL, operator, "", 0, strings.Fields(op.cmd)...)
		var want, fromTool, fromCLI map[string]any
		if w.Code != 200 || failed || json.Unmarshal(w.Body.Bytes(), &want) != nil || want[op.field] == nil ||
			json.Unmarshal([]byte(text), &fromTool) != nil || json.Unmarshal(cli, &fromCLI) != nil ||
			!reflect.DeepEqual(want, fromTool) || !reflect.DeepEqual(want, fromCLI) {
			t.Fatalf("%s, %s and %s disagree on operator JSON", op.route, op.tool, op.cmd)
		}
	}
	deny := func(token string, invoke func(string, string) (string, bool)) {
		t.Helper()
		for _, op := range reads {
			if text, failed := invoke(op.tool, `{}`); !failed || !strings.HasPrefix(text, "forbidden:") {
				t.Errorf("%s did not refuse a non-operator", op.tool)
			}
			run(t, ts.URL, token, "", 6, strings.Fields(op.cmd)...)
		}
	}
	for _, level := range []api.Level{api.LevelWrite, api.LevelProvision} {
		token := issueAPIToken(t, e.q, user.ID, orgID, level)
		deny(token, linkMCP(t, e, token))
	}
	// A panel instance admin only needs membership. A bearer needs both
	// roles, even for inherited write and provision in the open session.
	for _, rights := range []struct {
		role  string
		admin bool
		page  int
	}{{"member", true, 200}, {"owner", false, 404}} {
		if err := e.q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: member.ID, Role: rights.role}); err != nil {
			t.Fatal(err)
		}
		if err := e.q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: user.ID, IsAdmin: rights.admin}); err != nil {
			t.Fatal(err)
		}
		for _, op := range reads {
			if got := getWithCookie(t, e.h, base+op.page, cookie).Code; got != rights.page {
				t.Errorf("panel %s for %s/admin=%t: got %d, want %d", op.page, rights.role, rights.admin, got, rights.page)
			}
		}
		assertRoleRevokedPAT(t, e, operator, call)
		operator = issueAPIToken(t, e.q, user.ID, orgID, api.LevelOperator)
		call = linkMCP(t, e, operator)
		deny(operator, call)
		for tool, args := range map[string]string{
			"krill_set_env":    `{"app":"1","key":"MODE","value":"worker"}`,
			"krill_create_app": `{"environment":"demo/test","name":"web","image":"nginx","port":80}`,
		} {
			if text, failed := call(tool, args); !failed || !strings.HasPrefix(text, "forbidden:") {
				t.Errorf("demoted operator retained %s", tool)
			}
		}
		text, failed := call("krill_whoami", `{}`)
		var who api.WhoamiResult
		if failed || json.Unmarshal([]byte(text), &who) != nil || who.OrgID != orgID || who.Role != rights.role || who.CanWrite {
			t.Fatal("demoted operator should retain only organization read")
		}
	}
}
