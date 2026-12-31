package server_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
)

func TestDomainPathsRechecksGrantAfterHostWait(t *testing.T) {
	h, q, orgs, pool, _ := buildDeployServer(t, nil, noopEngine{})
	f := seedProvisionOn(t, h, q, orgs)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	owner, err := q.GetUserByEmail(ctx, "prov-owner@k.local")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: owner.ID, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	op := issueAPIToken(t, q, owner.ID, f.orgID, api.LevelOperator)
	const host = "prov-web.example.test"
	path := "/apps/" + i64(f.appID) + "/domain-paths"
	e := &linkEnv{h: h}
	var before api.DomainAssignment
	decodeInto(t, linkREST(e, op, "GET", path+"?host="+host, ""), &before)
	block, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer block.Rollback(context.Background())
	if _, err := block.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "krill.domain-host:"+host); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"host":%q,"expected_domain_id":%d,"expected_revision":%q,"mode":"prefixes","paths":["/api"]}`, host, before.DomainID, before.Revision)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- linkREST(e, op, "PUT", path, body) }()
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))`).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case w := <-done:
			t.Fatalf("did not wait for host lock: %d %s", w.Code, w.Body)
		case <-time.After(15 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: owner.ID, IsAdmin: false}); err != nil {
		t.Fatal(err)
	}
	if err := block.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case w := <-done:
		if w.Code != 403 {
			t.Fatalf("revoked while waiting: HTTP %d %s", w.Code, w.Body)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if row, err := q.GetDomain(ctx, before.DomainID); err != nil || row.Paths != "" {
		t.Fatal("revoked assignment was changed", err)
	}
}
