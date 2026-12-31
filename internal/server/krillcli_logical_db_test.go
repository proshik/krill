package server_test

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
)

const dbRoute = "/environments/proj/prod/databases"
const unlinkRoute = "/apps/proj/prod/web/unlink-database"

func dbOperator(t *testing.T, f provisionFixture) (string, db.Member) {
	t.Helper()
	ctx := t.Context()
	uid := mkUser(t, f.q, "data-admin@example.test")
	member, err := f.q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: f.orgID, UserID: uid, Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	return issueAPIToken(t, f.q, uid, f.orgID, api.LevelOperator), member
}

func dataFixture(t *testing.T, f provisionFixture) (db.LogicalDatabase, string, string) {
	t.Helper()
	ctx := t.Context()
	ld, err := f.q.CreateLogicalDatabase(ctx, db.CreateLogicalDatabaseParams{EnvironmentID: f.envID, InstanceID: f.instID, Name: "store", DbName: "private_db", Username: "private_role", Password: "write-canary"})
	if err != nil {
		t.Fatal(err)
	}
	makeLink := func(p db.CreateDBLinkParams, kind string, target int64) string {
		t.Helper()
		l, err := f.q.CreateDBLink(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		return `{"link_id":` + i64(l.ID) + `,"var":"` + p.VarName + `","field":"url","kind":"` + kind + `","target_id":` + i64(target) + `,"scheme":"` + p.Scheme + `","confirm":true}`
	}
	pg := makeLink(db.CreateDBLinkParams{ApplicationID: f.appID, LogicalDatabaseID: &ld.ID, VarName: "DB_URL", Field: "url", Scheme: "postgresql"}, "database", ld.ID)
	cache := makeLink(db.CreateDBLinkParams{ApplicationID: f.appID, InstanceID: &f.cacheID, VarName: "CACHE", Field: "url", Scheme: "redis"}, "server", f.cacheID)
	return ld, pg, cache
}

func TestKrillCLILogicalDBAPI(t *testing.T) {
	ctx := t.Context()
	f, pool := newProvisionServer(t, nil)
	op, m := dbOperator(t, f)
	if _, err := pool.Exec(ctx, `UPDATE api_tokens SET created_at=now()-interval '1 year' WHERE org_id=$1`, f.orgID); err != nil {
		t.Fatal(err)
	}
	ld, pg, cache := dataFixture(t, f)
	if _, err := f.q.CreateLogicalDatabase(ctx, db.CreateLogicalDatabaseParams{EnvironmentID: f.envID, InstanceID: f.instID, Name: "empty", DbName: "unused", Username: "private_role", Password: "write-canary"}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(f.h)
	defer ts.Close()
	run := buildCLI(t, t.TempDir())
	e := &linkEnv{h: f.h}
	call := linkMCP(t, e, op)
	dbid := i64(ld.ID)
	dbArgs := `{"environment":"proj/prod","database_id":` + dbid + `}`
	for _, tc := range []struct {
		path, tool, args string
		argv             []string
		fragments        []string
	}{
		{dbRoute, "krill_list_databases", `{"environment":"proj/prod"}`, []string{"databases", f.envPath}, []string{`"name":"empty"`, `"consumers":[]`, `"server":"main"`, `"app":"web"`}},
		{dbRoute + "/" + dbid, "krill_get_database", dbArgs, []string{"database", f.envPath, dbid}, []string{`"name":"store"`, `"var":"DB_URL"`, `"app":"web"`}},
		{"/apps/proj/prod/web/db-links", "krill_list_db_links", `{"app":"proj/prod/web"}`, []string{"db-links", i64(f.appID)}, []string{`"link_id":`, `"kind":"server"`, `"target":"cache"`, `"target":"store"`, `"scheme":"postgresql"`, `"scheme":"redis"`, `"field":"url"`}},
	} {
		w := linkREST(e, f.readTok, "GET", tc.path, "")
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: HTTP %d, want uncached metadata", tc.path, w.Code)
		}
		text, failed := call(tc.tool, tc.args)
		if failed {
			t.Fatal(tc.tool)
		}
		cli := run(t, ts.URL, f.readTok, "", 0, tc.argv...)
		var want any
		for _, raw := range [][]byte{w.Body.Bytes(), []byte(text), cli} {
			var out any
			if json.Unmarshal(raw, &out) != nil || out == nil || want != nil && !reflect.DeepEqual(want, out) {
				t.Fatalf("inconsistent %s", tc.tool)
			}
			want = out
			compact, _ := json.Marshal(out)
			for _, part := range tc.fragments {
				if !bytes.Contains(compact, []byte(part)) {
					t.Fatalf("%s missing %s", tc.tool, part)
				}
			}
			for _, secret := range []string{"write-canary", "private_role", "private_db", "password", "://", "advisory_locks"} {
				if bytes.Contains(raw, []byte(secret)) {
					t.Fatal("exposed protected data")
				}
			}
		}
		for _, tok := range []string{f.writeTok, f.provTok, op} {
			if w := linkREST(e, tok, "GET", tc.path, ""); w.Code != 200 {
				t.Fatalf("read: %d", w.Code)
			}
		}
	}
	stats := dbRoute + "/" + dbid + "/stats"
	if w := linkREST(e, op, "GET", stats, ""); w.Code != 503 {
		t.Fatalf("missing engine: %d", w.Code)
	}
	if text, failed := call("krill_database_stats", dbArgs); !failed || !strings.HasPrefix(text, "unavailable:") {
		t.Fatal("MCP reported absent stats")
	}
	run(t, ts.URL, op, "", 1, "database-stats", f.envPath, dbid)
	deny := func(token string, invoke func(string, string) (string, bool)) {
		t.Helper()
		for _, req := range []struct{ method, path, body, tool, args string }{
			{"GET", dbRoute + "/999999/stats", "", "krill_database_stats", dbArgs},
			{"POST", "/apps/999999/unlink-database", pg, "krill_unlink_database", `{"app":"proj/prod/web",` + pg[1:]},
		} {
			if w := linkREST(e, token, req.method, req.path, req.body); w.Code != 403 {
				t.Fatalf("access before lookup: %d", w.Code)
			}
			if text, failed := invoke(req.tool, req.args); !failed || !strings.HasPrefix(text, "forbidden:") {
				t.Fatalf("MCP retained %s", req.tool)
			}
		}
		run(t, ts.URL, token, pg, 6, "unlink-database", i64(f.appID))
		run(t, ts.URL, token, "", 6, "database-stats", f.envPath, dbid)
	}
	for _, tok := range []string{f.readTok, f.writeTok, f.provTok} {
		deny(tok, linkMCP(t, e, tok))
	}
	for _, role := range []string{"member", "admin"} {
		if err := f.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: m.ID, Role: role}); err != nil {
			t.Fatal(err)
		}
		if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: m.UserID, IsAdmin: role == "member"}); err != nil {
			t.Fatal(err)
		}
		assertRoleRevokedPAT(t, e, op, call)
		op = issueAPIToken(t, f.q, m.UserID, f.orgID, api.LevelOperator)
		call = linkMCP(t, e, op)
		deny(op, call)
		if _, failed := linkMCP(t, e, f.readTok)("krill_get_database", dbArgs); failed {
			t.Fatal("membership must retain metadata")
		}
	}
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: m.UserID, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{strings.Replace(pg, `true`, `false`, 1), strings.Replace(pg, `"scheme":"postgresql",`, "", 1), strings.Replace(pg, `true`, `false,"confirm":true`, 1)} {
		if w := linkREST(e, op, "POST", unlinkRoute, bad); w.Code != 400 {
			t.Fatalf("invalid confirmation: %d", w.Code)
		}
		if text, failed := call("krill_unlink_database", `{"app":"proj/prod/web",`+bad[1:]); !failed || !strings.HasPrefix(text, "invalid:") {
			t.Fatal("MCP accepted invalid confirmation")
		}
		run(t, ts.URL, op, bad, 2, "unlink-database", i64(f.appID))
	}
	run(t, ts.URL, op, strings.Replace(pg, "postgresql", "postgres", 1), 3, "unlink-database", i64(f.appID))
	if out := run(t, ts.URL, op, pg, 0, "unlink-database", i64(f.appID)); !bytes.Contains(out, []byte(`"link_id"`)) {
		t.Fatal("missing unlink receipt")
	}
	if _, err := f.q.CreateDBLink(ctx, db.CreateDBLinkParams{ApplicationID: f.appID, LogicalDatabaseID: &ld.ID, VarName: "DB_URL", Field: "url", Scheme: "postgresql"}); err != nil {
		t.Fatal(err)
	}
	run(t, ts.URL, op, pg, 2, "unlink-database", i64(f.appID))
	if text, failed := call("krill_unlink_database", `{"app":"proj/prod/web",`+cache[1:]); failed || !strings.Contains(text, `"link_id"`) {
		t.Fatal("MCP server unlink")
	}
	links, err := f.q.ListDBLinksByApplication(ctx, f.appID)
	if err != nil || len(links) != 1 || links[0].VarName != "DB_URL" {
		t.Fatal("replacement was lost or Redis still linked")
	}
}
