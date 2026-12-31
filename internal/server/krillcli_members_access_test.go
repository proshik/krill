package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/testutil"
)

func TestMembersRESTRequiresExplicitScope(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	u, err := q.CreateUser(ctx, db.CreateUserParams{Email: "membership@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	o, err := orgs.CreateOrg(ctx, u.ID, "Membership fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: u.ID, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	srv := New(config.Config{AgentAPIEnabled: true}, auth.NewService(q), orgs, q, nil, nil, nil, nil)
	tx := deploy.PoolConfigTx(pool)
	srv.SetDraftTransactions(tx)
	svc := api.NewService(q, nil, nil)
	svc.SetEnvTransactions(tx)
	srv.SetAPI(api.NewAuthenticator(q, orgs), svc)
	h := srv.Router()
	const session = "synthetic-member-access-session"
	if err := q.CreateSession(ctx, db.CreateSessionParams{Token: session, UserID: u.ID, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	mint := func(level, scope string) string {
		t.Helper()
		if scope != "" {
			form := url.Values{"name": {"scoped-" + scope}, "level": {"read"}, "expires": {"30d"}, "member_access": {scope}}
			r := httptest.NewRequest("POST", "https://panel.example.test/orgs/"+strconv.FormatInt(o.ID, 10)+"/api-tokens", strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.AddCookie(&http.Cookie{Name: auth.CookieName, Value: session})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Set-Cookie") != "" {
				t.Fatalf("secured scoped mint: %d", w.Code)
			}
			plain := regexp.MustCompile(`krill_pat_[A-Za-z0-9_-]{43}`).FindString(w.Body.String())
			if plain == "" {
				t.Fatal("no protected token receipt")
			}
			return plain
		}
		plain, prefix, hash, err := api.GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		_, err = q.CreateAPIToken(ctx, db.CreateAPITokenParams{UserID: u.ID, OrgID: o.ID, Name: level, Prefix: prefix, TokenHash: hash, Level: level})
		if err != nil {
			t.Fatal(err)
		}
		return plain
	}
	call := func(method, path, token, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s: got %d, want %d (%s)", method, path, rec.Code, want, rec.Body)
		}
		return rec.Body.String()
	}
	for _, level := range []string{"read", "write", "provision", "operator"} {
		token := mint(level, "")
		call("GET", "/members", token, "", 403)
		call("POST", "/members", token, `{"bad":true}`, 403)
	}
	reader := mint("read", "read")
	body := call("GET", "/members", reader, "", 200)
	if !strings.Contains(body, `"role":"owner"`) || !strings.Contains(body, `"self":true`) || strings.Contains(body, "email") || strings.Contains(body, "user_id") || strings.Contains(body, "password") {
		t.Fatalf("unexpected member projection: %s", body)
	}
	call("POST", "/members", reader, `{"bad":true}`, 403)
	manager := mint("read", "manage")
	call("POST", "/members", manager, `{"request_id":"0000000000000000000000000000000000000000000000000000000000000000","role":"member","confirm":true}`, 404)
	call("POST", "/members", manager, `{"request_id":"0000000000000000000000000000000000000000000000000000000000000000","role":"member","role":"admin","confirm":true}`, 400)
	other, err := q.CreateUser(ctx, db.CreateUserParams{Email: "second-owner@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	co, err := q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: o.ID, UserID: other.ID, Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := orgs.CreateOrg(ctx, other.ID, "Separate tenant")
	if err != nil {
		t.Fatal(err)
	}
	fm, err := q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: foreign.ID, UserID: other.ID})
	if err != nil {
		t.Fatal(err)
	}
	var page api.MemberPage
	if err := json.Unmarshal([]byte(call("GET", "/members", manager, "", 200)), &page); err != nil || len(page.Members) != 2 {
		t.Fatal("list crossed the tenant boundary or omitted an owner")
	}
	for _, m := range page.Members {
		if !m.Self && m.MemberID != co.ID {
			t.Fatal("unexpected member ID")
		}
		path := "/members/" + strconv.FormatInt(m.MemberID, 10)
		call("PUT", path+"/role", manager, fmt.Sprintf(`{"expected_revision":%q,"role":"member","confirm":true}`, m.Revision), 403)
		call("POST", path+"/remove", manager, fmt.Sprintf(`{"expected_revision":%q,"confirm":true}`, m.Revision), 403)
	}
	if len(page.Members[0].Revision) != 64 {
		t.Fatal("missing member revision")
	}
	call("POST", "/members/"+strconv.FormatInt(fm.ID, 10)+"/remove", manager, fmt.Sprintf(`{"expected_revision":%q,"confirm":true}`, page.Members[0].Revision), 404)
	for _, id := range []int64{page.Members[0].MemberID, co.ID, fm.ID} {
		if m, err := q.GetMemberByID(ctx, id); err != nil || m.Role != "owner" {
			t.Fatalf("denial changed an owner's membership: %v", err)
		}
	}

}
