package server_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/secret"
)

func TestPanelSettingsReturnToSection(t *testing.T) {
	h, q, svc := newServer(t)
	base, cookie, _, _, _ := rpFixture(t, h, q, svc, "admin@example.org")
	for _, tc := range []struct {
		action, section string
		values          url.Values
	}{
		{"registry", "s-source", url.Values{}},
		{"git-credential", "s-source", url.Values{}},
		{"ports", "s-ports", url.Values{"host_port": {"2345"}, "container_port": {"80"}, "protocol": {"tcp"}}},
		{"placement", "s-place", url.Values{"placement_mode": {"any"}}},
		{"volumes", "s-vol", url.Values{"name": {"data"}, "mount_path": {"/data"}}},
	} {
		r := postForm(t, h, base+"/"+tc.action, cookie, tc.values)
		if r.Code != http.StatusSeeOther || hasErrFlash(r) {
			t.Fatalf("%s failed: %d", tc.action, r.Code)
		}
		if got := r.Header().Get("Location"); got != base+"?tab=settings#"+tc.section {
			t.Errorf("%s: redirected to %q instead of %s", tc.action, got, tc.section)
		}
	}

	t.Run("auto-deploy", func(t *testing.T) {
		f := lifecycleServer(t, noopEngine{}, noopBuilder{}, false)
		secret.Init("panel-navigation-test-key")
		t.Cleanup(func() { secret.Init("") })
		for _, tc := range []struct {
			name, action string
			enabled      bool
		}{
			{"install", "regenerate", false},
			{"enable", "enable", true},
			{"disable", "disable", false},
		} {
			if !t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				before, err := api.PanelAutoDeploy(ctx, f.q, f.orgID, f.id)
				if err != nil {
					t.Fatal(err)
				}
				form := url.Values{"kind": {before.Kind}, "expected_revision": {before.Revision}, "confirm": {"true"}}
				if tc.name == "install" {
					form.Set("secret", strings.Repeat("5b", 32))
					form.Set("secure_channel_ready", "true")
				}
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "https://example.com"+f.ui+"/autodeploy/"+tc.action, strings.NewReader(form.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.AddCookie(f.cookie)
				w := httptest.NewRecorder()
				f.Config.Handler.ServeHTTP(w, req)
				if w.Code != http.StatusSeeOther || hasErrFlash(w) {
					t.Fatalf("%s failed: %d", tc.action, w.Code)
				}
				if got := w.Header().Get("Location"); got != f.ui+"?tab=settings#s-auto" {
					t.Errorf("%s: redirected to %q instead of auto-deploy settings", tc.action, got)
				}
				after, err := api.PanelAutoDeploy(ctx, f.q, f.orgID, f.id)
				if err != nil || !after.CredentialConfigured || after.Enabled != tc.enabled || after.Revision == before.Revision {
					t.Fatalf("%s did not save the expected auto-deploy state: %v", tc.action, err)
				}
			}) {
				return
			}
		}
	})
}

func TestPanelBackupReturnWithoutReferer(t *testing.T) {
	h, q, svc := newServer(t)
	org, project, env, id := seedBackupFixture(t, q, svc, "owner@example.org")
	base := "/orgs/" + i64(org) + "/projects/" + i64(project) + "/environments/" + i64(env) + "/databases/" + i64(id)
	r := postSchedulePolicy(t, h, base+"/backups", loginAs(t, q, "owner@example.org"), url.Values{
		"destination_id": {i64(destID(t, q, org))}, "schedule_preset": {"off"}, "retention": {"7"},
	})
	if hasErrFlash(r) || r.Header().Get("Location") != base+"#backups" {
		t.Errorf("backup form lost its database: %q", r.Header().Get("Location"))
	}
}

func TestPanelCanvasFiltersRequireCards(t *testing.T) {
	h, q, svc := newServerWithNodesEngine(t, nodesEngine{live: []docker.SwarmNode{{ID: "n1", Role: "manager"}}})
	base, cookie, orgID := nodesOrg(t, q, svc, "operator@example.org", "Example")
	p, err := svc.CreateProject(t.Context(), orgID, "project", "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := svc.CreateEnvironment(t.Context(), p.ID, "production")
	if err != nil {
		t.Fatal(err)
	}
	url := base + "/projects/" + i64(p.ID) + "/environments/" + i64(env.ID)
	check := func(state string, filters bool) {
		t.Helper()
		for _, path := range []string{url, url + "/statuses"} {
			r := getWithCookie(t, h, path, cookie)
			if r.Code != http.StatusOK || strings.Contains(r.Body.String(), `id="cn-n1"`) != filters {
				t.Errorf("%s: %s status=%d, want node count present=%t", state, path, r.Code, filters)
			}
		}
	}
	check("empty", false)
	if _, err := q.CreateSystem(t.Context(), db.CreateSystemParams{EnvironmentID: env.ID, Name: "store"}); err != nil {
		t.Fatal(err)
	}
	check("only a system", false)
	if _, err := q.CreateApplication(t.Context(), db.CreateApplicationParams{EnvironmentID: env.ID, Name: "web", SourceType: "image", Image: "web", Tag: "1", Domain: "web.example.org", Port: 8080}); err != nil {
		t.Fatal(err)
	}
	check("app", true)
}

func TestPanelUsedByDestinations(t *testing.T) {
	f := newBucketFixture(t, "owner@example.org")
	ctx := t.Context()
	bucket, err := f.q.CreateS3Bucket(ctx, db.CreateS3BucketParams{InstanceID: f.inst.ID, EnvironmentID: f.env.ID, Name: "uploads"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.q.CreateBucketLink(ctx, db.CreateBucketLinkParams{ApplicationID: f.app.ID, BucketID: bucket.ID, VarName: "UPLOADS", Field: "bucket"}); err != nil {
		t.Fatal(err)
	}
	memberID := mkUser(t, f.q, "member@example.org")
	if _, err := f.q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: f.org.ID, UserID: memberID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	paths := []string{f.envBase + "/databases", f.envBase + "/buckets/" + i64(bucket.ID)}
	for _, engine := range []string{"redis", "postgres"} {
		inst, err := f.q.CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: f.org.ID, Engine: engine, Name: engine, AppName: "test-" + engine, Image: engine, Superuser: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		link := db.CreateDBLinkParams{ApplicationID: f.app.ID, VarName: strings.ToUpper(engine), Scheme: engine, Field: "url"}
		if engine == "redis" {
			link.InstanceID = &inst.ID
			paths = append(paths, "/orgs/"+i64(f.org.ID)+"/db-servers/"+i64(inst.ID))
		} else {
			ld, err := f.q.CreateLogicalDatabase(ctx, db.CreateLogicalDatabaseParams{EnvironmentID: f.env.ID, InstanceID: inst.ID, Name: "store", DbName: "store", Username: "store"})
			if err != nil {
				t.Fatal(err)
			}
			link.LogicalDatabaseID = &ld.ID
			paths = append(paths, f.envBase+"/databases/"+i64(ld.ID))
		}
		if _, err := f.q.CreateDBLink(ctx, link); err != nil {
			t.Fatal(err)
		}
	}
	member := loginAs(t, f.q, "member@example.org")
	for _, path := range paths {
		for cookie, dest := range map[*http.Cookie]string{member: f.appBase, f.cookie: f.appBase + "?tab=variables"} {
			r := getWithCookie(t, f.h, path, cookie)
			if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), `href="`+dest+`"`) {
				t.Errorf("%s status=%d, want app link %q", path, r.Code, dest)
			}
		}
	}
}

func TestPanelNodeDestinations(t *testing.T) {
	eng := nodesEngine{live: []docker.SwarmNode{
		{ID: "manager-a", Role: "manager", Leader: true},
		{ID: "worker-a", Role: "worker", Hostname: "same"},
		{ID: "worker-b", Role: "worker", Hostname: "same"},
	}}
	h, q, svc := newServerWithNodesEngine(t, eng)
	base, cookie, _ := nodesOrg(t, q, svc, "operator@example.org", "Example")
	for _, id := range []string{"worker-b", "gone"} {
		_, err := q.CreateClusterNode(t.Context(), db.CreateClusterNodeParams{Name: "registered-" + id, SwarmNodeID: id, SshHost: "192.0.2.1", SshPort: 22, SshUser: "fixture", SshKey: "enc:v1:invalid", HostKey: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
	}
	get := func(path string) string {
		t.Helper()
		r := getWithCookie(t, h, base+path, cookie)
		if r.Code != 200 {
			t.Fatalf("%s: %d", path, r.Code)
		}
		return r.Body.String()
	}
	nodes, topology, firewall := get("/nodes"), get("/topology"), get("/firewall")
	for _, n := range eng.live {
		id := "swarm-" + n.ID
		href := `href="` + base + `/nodes#` + id + `"`
		if strings.Count(nodes, `id="`+id+`"`) != 1 || !strings.Contains(topology, href) {
			t.Errorf("topology has no unique destination for %s", n.ID)
		}
		if strings.Contains(firewall, href) != (n.ID != "worker-a") {
			t.Errorf("incorrect firewall link for %s", n.ID)
		}
	}
	if strings.Count(firewall, `/nodes#`) != 2 || !strings.Contains(firewall, "registered-gone") {
		t.Error("missing worker must remain visible without a link")
	}
	eng.live[1].Role = "manager"
	if strings.Contains(get("/firewall"), "/nodes#swarm-manager-a") {
		t.Error("multiple managers: leader need not be the local control plane")
	}
}
