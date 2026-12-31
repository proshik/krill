package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
)

func holdMemberWrites(t *testing.T, f memberFixture) pgx.Tx {
	t.Helper()
	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if err := api.LockMemberOrganization(t.Context(), tx, f.org); err != nil {
		t.Fatal(err)
	}
	return tx
}

func waitMemberWriters(t *testing.T, f memberFixture, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	every := time.NewTicker(10 * time.Millisecond)
	defer every.Stop()
	for {
		var queued int
		err := f.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`).Scan(&queued)
		if err != nil {
			t.Fatal(err)
		}
		if queued >= n {
			return
		}
		select {
		case <-every.C:
		case <-ctx.Done():
			t.Fatal("writers did not reach the organization lock")
		}
	}
}

func TestMemberMintWaitDoesNotUseReplacementMembership(t *testing.T) {
	f := newMemberFixture(t, false)
	ctx := t.Context()
	old, err := f.q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: f.org, UserID: f.coOwner})
	if err != nil {
		t.Fatal(err)
	}
	tx := holdMemberWrites(t, f)
	code := make(chan int, 1)
	go func() {
		code <- f.post("/orgs/"+i64(f.org)+"/api-tokens", f.coCookie, url.Values{"name": {"waiting mint"}, "expires": {"30d"}, "level": {"read"}, "member_access": {"manage"}}, "").Code
	}()
	waitMemberWriters(t, f, 1)
	if _, err := tx.Exec(ctx, `DELETE FROM members WHERE id=$1`, old.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO members(organization_id,user_id,role) VALUES($1,$2,'owner')`, f.org, f.coOwner); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-code:
		if got != http.StatusForbidden {
			t.Fatalf("waiting mint used replacement membership: %d", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waiting mint did not return")
	}
	rows, err := f.q.ListAPITokensByUserAndOrg(ctx, db.ListAPITokensByUserAndOrgParams{UserID: f.coOwner, OrgID: f.org})
	if err != nil || len(rows) != 0 {
		t.Fatal("waiting mint left a token")
	}
}

func TestMembersConcurrentOwnersCannotRemoveEachOther(t *testing.T) {
	f := newMemberFixture(t, false)
	ctx := t.Context()
	base := "/orgs/" + i64(f.org) + "/members/"
	a, err := f.q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: f.org, UserID: f.owner})
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: f.org, UserID: f.coOwner})
	if err != nil {
		t.Fatal(err)
	}
	formA := memberTestForm(t, f.h, f.ownerCookie, f.org, b.ID, "")
	formB := memberTestForm(t, f.h, f.coCookie, f.org, a.ID, "")
	tx := holdMemberWrites(t, f)
	codes := make(chan int, 2)
	go func() { codes <- f.post(base+i64(b.ID)+"/remove", f.ownerCookie, formA, "").Code }()
	go func() { codes <- f.post(base+i64(a.ID)+"/remove", f.coCookie, formB, "").Code }()
	waitMemberWriters(t, f, 2)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := map[int]int{}
	for range 2 {
		select {
		case status := <-codes:
			got[status]++
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent removal did not return")
		}
	}
	if got[303] != 1 || got[403] != 1 {
		t.Fatalf("unexpected competing removals: %v", got)
	}
	n, err := f.q.CountOwners(ctx, f.org)
	if err != nil || n != 1 {
		t.Fatalf("remaining owners: %d", n)
	}
}

func TestWaitingMemberWriteRechecksPATBeforeTarget(t *testing.T) {
	f := newMemberFixture(t, true)
	token := f.mintMember(t)
	tx := holdMemberWrites(t, f)
	status := make(chan int, 1)
	go func() {
		request := httptest.NewRequest("POST", "/api/v1/members/999999/remove", strings.NewReader(`{"expected_revision":"`+strings.Repeat("a", 64)+`","confirm":true}`))
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
		reply := httptest.NewRecorder()
		f.h.ServeHTTP(reply, request)
		status <- reply.Code
	}()
	waitMemberWriters(t, f, 1)
	if _, err := tx.Exec(t.Context(), `UPDATE members SET role='admin' WHERE organization_id=$1 AND user_id=$2`, f.org, f.owner); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-status:
		if got != 403 {
			t.Fatalf("waiting operation examined a missing target after revocation: %d", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waiting member write did not return")
	}
	rows, err := f.q.ListMembers(t.Context(), f.org)
	if err != nil || len(rows) != 2 {
		t.Fatal("refused operation changed membership")
	}
}

func TestWaitingMemberConsentExpiredInPostgres(t *testing.T) {
	f := newMemberFixture(t, true)
	token := f.mintMember(t)
	reference := f.reference(t, f.org, "member")
	tx := holdMemberWrites(t, f)
	done := make(chan int, 1)
	go func() {
		done <- linkREST(&linkEnv{h: f.h}, token, "POST", "/members", `{"request_id":"`+reference+`","role":"member","confirm":true}`).Code
	}()
	waitMemberWriters(t, f, 1)
	if _, err := tx.Exec(t.Context(), `UPDATE member_join_requests SET expires_at=clock_timestamp()-interval '1 second' WHERE org_id=$1 AND user_id=$2`, f.org, f.target); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 404 {
			t.Fatalf("expired consent after wait: %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waiting consent did not return")
	}
	rows, err := f.q.ListMembers(t.Context(), f.org)
	if err != nil || len(rows) != 2 {
		t.Fatal("expired consent created a membership")
	}
}
