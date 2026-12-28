package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
)

// TestMemberCannotMutateApp locks in the Critical fix that all app POST mutations
// live under RequireRole(admin). A plain "member" of the org must be blocked with
// 403 BEFORE the handler runs (so no deployer/engine is needed for these paths),
// while an owner passes the RBAC gate (and is therefore not 403 on the same paths).
func TestMemberCannotMutateApp(t *testing.T) {
	h, q, orgSvc := newServer(t)
	ctx := context.Background()

	// Owner builds the org → project → environment → app chain.
	ownerID := mkUser(t, q, "rbac-owner@k.local")
	o, _ := orgSvc.CreateOrg(ctx, ownerID, "Org")
	p, _ := orgSvc.CreateProject(ctx, o.ID, "Proj", "")
	e, _ := orgSvc.CreateEnvironment(ctx, p.ID, "production")
	a, err := q.CreateApplication(ctx, db.CreateApplicationParams{
		EnvironmentID: e.ID, Name: "web", Image: "nginx", Tag: "alpine",
		Domain: "rbac.example.com", Port: 80, SourceType: "image",
		GitUrl: "", GitBranch: "", DockerfilePath: "Dockerfile",
	})
	if err != nil {
		t.Fatalf("create application: %v", err)
	}

	// Put the app into a non-default status so a blocked /stop (which would set
	// "idle") is observably a no-op. Apps default to "idle".
	if err := q.UpdateApplicationStatus(ctx, db.UpdateApplicationStatusParams{ID: a.ID, Status: deploy.StatusRunning}); err != nil {
		t.Fatalf("seed running status: %v", err)
	}

	// A SECOND user joined to the same org as a plain member.
	memberID := mkUser(t, q, "rbac-member@k.local")
	if _, err := q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: o.ID, UserID: memberID, Role: "member"}); err != nil {
		t.Fatalf("add member: %v", err)
	}

	base := "/orgs/" + i64(o.ID) + "/projects/" + i64(p.ID) +
		"/environments/" + i64(e.ID) + "/apps/" + i64(a.ID)

	// The mutating POST paths that must be admin-gated.
	mutations := []string{"/deploy", "/apply-settings", "/stop", "/env", "/advanced"}

	// As a member: every mutation must be 403, blocked by RequireRole before the
	// handler — so the nil deployer/engine in the test server is never reached.
	memberCookie := loginAs(t, q, "rbac-member@k.local")
	for _, suffix := range mutations {
		rec := postForm(t, h, base+suffix, memberCookie, url.Values{})
		if rec.Code != http.StatusForbidden {
			t.Errorf("member POST %s want 403, got %d", suffix, rec.Code)
		}
		// The member must not have stopped/idled the app via /stop.
		if suffix == "/stop" {
			got, gerr := q.GetApplication(ctx, a.ID)
			if gerr != nil {
				t.Fatalf("GetApplication after member /stop: %v", gerr)
			}
			if got.Status == deploy.StatusIdle {
				t.Errorf("member /stop must not mark app idle, status=%q", got.Status)
			}
		}
	}

	// The fixture has no deploy worker, so exercise only owner actions that do not enqueue.
	ownerCookie := loginAs(t, q, "rbac-owner@k.local")
	for _, suffix := range []string{"/stop", "/env", "/advanced"} {
		form := url.Values{}
		if suffix == "/advanced" {
			// saveAdvanced requires a valid minimal form to reach the success path.
			form = url.Values{"replicas": {"1"}, "restart_condition": {"any"}}
		}
		if suffix == "/env" {
			form.Set("env", "")
		}
		if suffix != "/stop" {
			form.Set("expected_revision", formRevision(t, h, base, ownerCookie, suffix[1:]))
		}
		rec := postForm(t, h, base+suffix, ownerCookie, form)
		if rec.Code != http.StatusSeeOther || hasErrFlash(rec) {
			t.Errorf("owner POST %s failed: HTTP %d", suffix, rec.Code)
		}
	}
}

// TestMemberCannotSeeEnvValues locks in the Critical fix that app env values
// (secrets) are never rendered for read-only members: the env tab silently
// falls back to General for non-admins, and the tab link is hidden. Owners
// still see the values.
func TestMemberCannotSeeEnvValues(t *testing.T) {
	h, q, orgSvc := newServer(t)
	ctx := context.Background()

	ownerID := mkUser(t, q, "envsec-owner@k.local")
	o, _ := orgSvc.CreateOrg(ctx, ownerID, "Org")
	p, _ := orgSvc.CreateProject(ctx, o.ID, "Proj", "")
	e, _ := orgSvc.CreateEnvironment(ctx, p.ID, "production")
	a, err := q.CreateApplication(ctx, db.CreateApplicationParams{
		EnvironmentID: e.ID, Name: "web", Image: "nginx", Tag: "alpine",
		Domain: "envsec.example.com", Port: 80, SourceType: "image",
		GitUrl: "", GitBranch: "", DockerfilePath: "Dockerfile",
	})
	if err != nil {
		t.Fatalf("create application: %v", err)
	}

	base := "/orgs/" + i64(o.ID) + "/projects/" + i64(p.ID) +
		"/environments/" + i64(e.ID) + "/apps/" + i64(a.ID)

	// Owner stores a secret env value.
	const secret = "s3cr3t-value-xyz"
	ownerCookie := loginAs(t, q, "envsec-owner@k.local")
	if rec := postForm(t, h, base+"/env", ownerCookie, url.Values{"expected_revision": {formRevision(t, h, base, ownerCookie, "env")}, "env": {"SECRET_TOKEN=" + secret}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("owner saveEnv want 303, got %d", rec.Code)
	}

	memberID := mkUser(t, q, "envsec-member@k.local")
	if _, err := q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: o.ID, UserID: memberID, Role: "member"}); err != nil {
		t.Fatalf("add member: %v", err)
	}
	memberCookie := loginAs(t, q, "envsec-member@k.local")

	get := func(cookie *http.Cookie) string {
		req := httptest.NewRequest(http.MethodGet, base+"/?tab=env", nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET ?tab=env want 200, got %d", rec.Code)
		}
		return rec.Body.String()
	}

	if body := get(memberCookie); strings.Contains(body, secret) {
		t.Errorf("member must NOT see env values, but the secret is in the response")
	} else if strings.Contains(body, "env-textarea") {
		t.Errorf("member must NOT get the env editor (tab should fall back to General)")
	}
	if body := get(ownerCookie); !strings.Contains(body, secret) {
		t.Errorf("owner must still see env values on the env tab")
	}
}

func TestPanelDraftAdminOnly(t *testing.T) {
	h, q, orgs := newServer(t)
	base, owner, id := domainFixture(t, h, q, orgs, "draft.example.test")
	chain, err := q.GetApplicationChain(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	uid := mkUser(t, q, "editor@example.test")
	member, err := q.CreateMember(t.Context(), db.CreateMemberParams{OrganizationID: chain.OrgID, UserID: uid, Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	editor := loginAs(t, q, "editor@example.test")
	for tab, form := range map[string]url.Values{
		"advanced": {"replicas": {"1"}, "restart_condition": {"any"}, "command": {"command-canary"}, "predeploy_command": {"before-canary"}, "healthcheck_cmd": {"probe-canary"}},
		"env":      {"env": {"KEY=secret-canary"}},
	} {
		form.Set("expected_revision", formRevision(t, h, base, editor, tab))
		req := httptest.NewRequest("POST", base+"/"+tab, strings.NewReader(form.Encode()))
		req.AddCookie(editor)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://foreign.example.test")
		denied := httptest.NewRecorder()
		h.ServeHTTP(denied, req)
		if denied.Code != 403 {
			t.Fatal("cross-origin POST not rejected", tab, denied.Code)
		}
		if rec := postForm(t, h, base+"/"+tab, editor, form); rec.Code != 303 || hasErrFlash(rec) {
			t.Fatal("admin save failed", tab)
		}
	}
	if err := q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: member.ID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	for _, tab := range []string{"advanced", "env"} {
		req := httptest.NewRequest("GET", base+"?tab="+tab, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		req.AddCookie(owner)
		page := httptest.NewRecorder()
		h.ServeHTTP(page, req)
		if page.Code != 200 || page.Header().Get("Content-Encoding") != "" || page.Header().Get("Cache-Control") != "no-store" || !strings.Contains(page.Body.String(), `hx-history="false"`) || !strings.Contains(page.Body.String(), "canary") {
			t.Fatal("editor not private or missing saved data", tab)
		}
		view := getWithCookie(t, h, base+"?tab="+tab, editor)
		if view.Code != 200 || strings.Contains(view.Body.String(), "canary") || revisionInput.Match(view.Body.Bytes()) {
			t.Fatal("member saw secret or editable form", tab)
		}
	}
}

// TestSaveEnvPersists verifies the saveEnv success path: an owner POST persists
// the parsed env map via UpdateApplicationEnv (no engine/deployer involved).
func TestSaveEnvPersists(t *testing.T) {
	h, q, orgSvc := newServer(t)
	ctx := context.Background()
	base, cookie, appID := domainFixture(t, h, q, orgSvc, "saveenv.example.com")

	rec := postForm(t, h, base+"/env", cookie, url.Values{
		"expected_revision": {formRevision(t, h, base, cookie, "env")},
		"env":               {"FOO=bar\nBAZ=qux"},
	})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("saveEnv want 303, got %d body: %s", rec.Code, rec.Body.String())
	}

	a, err := q.GetApplication(ctx, appID)
	if err != nil {
		t.Fatalf("GetApplication: %v", err)
	}
	if a.EnvText != "FOO=bar\nBAZ=qux" {
		t.Errorf("EnvText want %q, got %q", "FOO=bar\nBAZ=qux", a.EnvText)
	}
}

// TestStopAppMarksIdle verifies stopApp's nil-engine path: with no engine wired
// (as in the test server) it skips the scale-to-zero and simply marks the app
// idle, then redirects with 303.
func TestStopAppMarksIdle(t *testing.T) {
	h, q, orgSvc := newServer(t)
	ctx := context.Background()
	base, cookie, appID := domainFixture(t, h, q, orgSvc, "stopapp.example.com")

	rec := postForm(t, h, base+"/stop", cookie, url.Values{})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("stopApp want 303, got %d body: %s", rec.Code, rec.Body.String())
	}

	a, err := q.GetApplication(ctx, appID)
	if err != nil {
		t.Fatalf("GetApplication: %v", err)
	}
	if a.Status != deploy.StatusIdle {
		t.Errorf("Status want %q, got %q", deploy.StatusIdle, a.Status)
	}
}
