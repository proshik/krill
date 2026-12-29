package server_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
)

func TestLogicalDBAPIRefuseBeforeBody(t *testing.T) {
	f, _ := newProvisionServer(t, nil)
	ts := httptest.NewServer(f.h)
	defer ts.Close()
	c, err := net.DialTimeout("tcp", ts.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(c, "POST /api/v1%s HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer %s\r\nContent-Length: 128\r\n\r\n{", unlinkRoute, f.provTok); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 403 || !res.Close {
		t.Fatal("expected early denial and connection close")
	}
}

func TestLogicalDBAPIStatsLockedServer(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	op, m := dbOperator(t, f)
	ld, _, _ := dataFixture(t, f)
	ctx, cancel := context.WithTimeout(t.Context(), 7*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `SELECT id FROM db_instances WHERE id=$1 FOR UPDATE`, f.instID); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequestWithContext(ctx, "GET", "/api/v1"+dbRoute+"/"+i64(ld.ID)+"/stats", nil)
	r.Header.Set("Authorization", "Bearer "+op)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if ctx.Err() != nil || w.Code != 503 {
		t.Fatalf("locked server blocked diagnostics or returned HTTP %d", w.Code)
	}
	if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: m.UserID, IsAdmin: false}); err != nil {
		t.Fatal(err)
	}
}

func TestLogicalDBAPIExactEnvironment(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	op, _ := dbOperator(t, f)
	ld, _, _ := dataFixture(t, f)
	if _, err := pool.Exec(t.Context(), `UPDATE environments SET name='prod ' WHERE id=$1`, f.envID); err != nil {
		t.Fatal(err)
	}
	e := &linkEnv{h: f.h}
	path := "/environments/proj/prod%20/databases/" + i64(ld.ID)
	if w := linkREST(e, op, "GET", path, ""); w.Code != 200 {
		t.Errorf("exact REST path: %d", w.Code)
	}
	if w := linkREST(e, op, "GET", dbRoute, ""); w.Code != 404 {
		t.Error("trimmed request must not resolve")
	}
	if _, failed := linkMCP(t, e, op)("krill_get_database", `{"environment":"proj/prod ","database_id":`+i64(ld.ID)+`}`); failed {
		t.Error("exact MCP path refused")
	}
	ts := httptest.NewServer(f.h)
	defer ts.Close()
	buildCLI(t, t.TempDir())(t, ts.URL, op, "", 0, "database", "proj/prod ", i64(ld.ID))
}

func TestLogicalDBAPIRevokedSession(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	op, m := dbOperator(t, f)
	sid := mcpInit(t, f.h, op)
	request := func(want int) {
		t.Helper()
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, mcpRequest("/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"krill_list_databases","arguments":{"environment":"proj/prod"}}}`, op, sid))
		if rec.Code != want || want == 401 && !strings.Contains(rec.Body.String(), "unauthorized") {
			t.Fatalf("session: HTTP %d, want %d", rec.Code, want)
		}
	}
	request(200)
	if err := f.q.DeleteMember(t.Context(), m.ID); err != nil {
		t.Fatal(err)
	}
	request(401)
	if _, err := f.q.CreateMember(t.Context(), db.CreateMemberParams{OrganizationID: f.orgID, UserID: m.UserID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	request(200)
	// Restore the fixture row with the original ID only to close the SDK session.
	var id int64
	if err := pool.QueryRow(t.Context(), `DELETE FROM api_tokens WHERE user_id=$1 RETURNING id`, m.UserID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	request(401)
	if _, err := pool.Exec(t.Context(), `INSERT INTO api_tokens (id,user_id,org_id,name,token_hash,prefix,level) VALUES ($1,$2,$3,'cleanup',$4,$5,'read')`, id, m.UserID, f.orgID, api.HashToken(op), api.PrefixOf(op)); err != nil {
		t.Fatal(err)
	}
	r := mcpRequest("/mcp", "", op, sid)
	r.Method = http.MethodDelete
	f.h.ServeHTTP(httptest.NewRecorder(), r)
}
