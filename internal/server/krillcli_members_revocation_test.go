package server

import (
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/testutil"
)

func TestMemberRevocationWithLegacySQL(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	u, err := q.CreateUser(ctx, db.CreateUserParams{Email: "revocation@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := org.NewService(q).CreateOrg(ctx, u.ID, "Revocation A")
	if err != nil {
		t.Fatal(err)
	}
	b, err := org.NewService(q).CreateOrg(ctx, u.ID, "Revocation B")
	if err != nil {
		t.Fatal(err)
	}
	m, err := q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: a.ID, UserID: u.ID})
	if err != nil {
		t.Fatal(err)
	}
	mint := func(orgID int64, name, level string) int64 {
		t.Helper()
		v, err := q.CreateAPIToken(ctx, db.CreateAPITokenParams{UserID: u.ID, OrgID: orgID, Name: name, Level: level, Prefix: name, TokenHash: name})
		if err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	read := mint(a.ID, "ordinary", "read")
	scoped := mint(a.ID, "scoped", "read")
	write := mint(a.ID, "write", "write")
	provision := mint(a.ID, "provision", "provision")
	op := mint(a.ID, "operator", "operator")
	other := mint(b.ID, "other", "operator")
	exec(`INSERT INTO api_token_member_grants (token_id,member_id,access) VALUES ($1,$2,'manage')`, scoped, m.ID)
	exec(`INSERT INTO member_join_requests (id,org_id,user_id,role,expires_at,accepted_member_id) VALUES ('consumed',$1,$2,'member',now()+interval '10 min',$3),('pending',$1,$2,'member',now()+interval '10 min',null),('other',$4,$2,'member',now()+interval '10 min',null)`, a.ID, u.ID, m.ID, b.ID)
	assertCount := func(want int, sql string, args ...any) {
		t.Helper()
		var got int
		if err := pool.QueryRow(ctx, sql, args...).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("count: got %d, want %d (%s)", got, want, sql)
		}
	}
	tokens := `SELECT count(*) FROM api_tokens WHERE id=ANY($1::bigint[])`
	all := []int64{read, scoped, write, provision, op, other}
	exec(`UPDATE members SET role='owner' WHERE id=$1`, m.ID)
	assertCount(6, tokens, all)
	exec(`UPDATE members SET role='admin' WHERE id=$1`, m.ID)
	exec(`UPDATE members SET role='owner' WHERE id=$1`, m.ID)
	assertCount(0, tokens, []int64{scoped, write, provision, op})
	assertCount(2, tokens, []int64{read, other})
	assertCount(2, `SELECT count(*) FROM member_join_requests WHERE org_id=$1`, a.ID)
	exec(`DELETE FROM members WHERE id=$1`, m.ID)
	exec(`INSERT INTO members (organization_id,user_id,role) VALUES ($1,$2,'member')`, a.ID, u.ID)
	assertCount(0, tokens, all[:5])
	assertCount(1, tokens, []int64{other})
	assertCount(0, `SELECT count(*) FROM member_join_requests WHERE org_id=$1`, a.ID)
	assertCount(1, `SELECT count(*) FROM member_join_requests WHERE org_id=$1`, b.ID)
	assertCount(0, `SELECT count(*) FROM members WHERE id=$1`, m.ID)
}
