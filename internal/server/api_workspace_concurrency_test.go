package server_test

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/org"
)

func TestWorkspaceCreateAndRenameSerialize(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	ctx := t.Context()
	h := &linkEnv{h: f.h}
	token, member := dbOperator(t, f)
	second := issueAPIToken(t, f.q, member.UserID, f.orgID, api.LevelOperator)
	post := func(token, path, body string) *httptest.ResponseRecorder {
		return linkREST(h, token, "POST", path, body)
	}
	pair := func(one, two func() *httptest.ResponseRecorder) []*httptest.ResponseRecorder {
		start := make(chan struct{})
		results := make(chan *httptest.ResponseRecorder, 2)
		go func() { <-start; results <- one() }()
		go func() { <-start; results <- two() }()
		close(start)
		return []*httptest.ResponseRecorder{<-results, <-results}
	}
	checkRace := func(results []*httptest.ResponseRecorder, wantConflict bool) int64 {
		t.Helper()
		var id int64
		var made, conflicts int
		for _, w := range results {
			if w.Code == 409 {
				conflicts++
				continue
			}
			var r workspaceReceipt
			decodeInto(t, w, &r)
			if r.Created == nil || r.ID <= 0 || (id != 0 && r.ID != id) {
				t.Fatal("create receipts disagreed about the resource")
			}
			id = r.ID
			if *r.Created {
				made++
			}
		}
		if made != 1 || (conflicts == 1) != wantConflict {
			t.Fatalf("created=%d, conflicts=%d", made, conflicts)
		}
		return id
	}
	pID := checkRace(pair(func() *httptest.ResponseRecorder {
		return post(token, "/projects", `{"name":"concurrent","description":"first"}`)
	}, func() *httptest.ResponseRecorder {
		return post(second, "/projects", `{"name":"concurrent","description":"first"}`)
	}), false)
	_ = checkRace(pair(func() *httptest.ResponseRecorder {
		return post(token, "/projects", `{"name":"collision","description":"first"}`)
	}, func() *httptest.ResponseRecorder {
		return post(second, "/projects", `{"name":"collision","description":"other"}`)
	}), true)
	revision := func(id int64) string {
		t.Helper()
		var c api.WorkspaceCatalog
		decodeInto(t, linkREST(h, token, "GET", "/workspace?project_id="+i64(id), ""), &c)
		if len(c.Projects) != 1 {
			t.Fatal("project missing")
		}
		return c.Projects[0].Revision
	}
	startRevision := revision(pID)
	path := "/projects/" + i64(pID)
	envInput := fmt.Sprintf(`{"name":"Trial.Run","expected_revision":%q}`, startRevision)
	_ = checkRace(pair(func() *httptest.ResponseRecorder { return post(token, path+"/environments", envInput) }, func() *httptest.ResponseRecorder { return post(second, path+"/environments", envInput) }), false)

	owner := loginAs(t, f.q, "prov-owner@k.local")
	panelProject := "/orgs/" + i64(f.orgID) + "/projects/" + i64(pID)
	if w := postForm(t, f.h, panelProject+"/rename", owner, url.Values{"name": {"Temporary"}}); w.Code != 303 {
		t.Fatalf("panel rename %d", w.Code)
	}
	replacement, err := org.NewService(f.q).CreateProject(ctx, f.orgID, "replacement", "")
	if err != nil {
		t.Fatal(err)
	}
	replacementPanel := "/orgs/" + i64(f.orgID) + "/projects/" + i64(replacement.ID)
	if w := postForm(t, f.h, replacementPanel+"/rename", owner, url.Values{"name": {"concurrent"}}); w.Code != 303 {
		t.Fatalf("panel project name reuse status %d", w.Code)
	}
	if w := post(token, path+"/environments", envInput); w.Code != 409 {
		t.Fatalf("old name now resolves to a different project, but write returned %d", w.Code)
	}
	if envs, err := f.q.ListEnvironments(ctx, replacement.ID); err != nil || len(envs) != 0 {
		t.Fatal("stale write was redirected to the namesake", err)
	}
	if w := postForm(t, f.h, panelProject+"/rename", owner, url.Values{"name": {"concurrent"}}); w.Code != 303 {
		t.Fatalf("panel rename ABA status %d", w.Code)
	}
	if current := revision(pID); current == startRevision {
		t.Fatal("panel rename ABA preserved the old revision")
	}
	if w := post(token, path+"/environments", envInput); w.Code != 409 {
		t.Fatalf("old parent revision status %d", w.Code)
	}
	stale := fmt.Sprintf(`{"name":"Do not change","expected_revision":%q}`, startRevision)
	if w := post(token, path+"/rename", stale); w.Code != 409 {
		t.Fatalf("old rename revision status %d", w.Code)
	}

	other, err := org.NewService(f.q).CreateProject(ctx, f.orgID, "second", "")
	if err != nil {
		t.Fatal(err)
	}
	a, b := revision(pID), revision(other.ID)
	otherPath := "/projects/" + i64(other.ID)
	results := pair(func() *httptest.ResponseRecorder {
		return post(token, path+"/rename", fmt.Sprintf(`{"name":"shared display","expected_revision":%q}`, a))
	}, func() *httptest.ResponseRecorder {
		return post(second, otherPath+"/rename", fmt.Sprintf(`{"name":"shared display","expected_revision":%q}`, b))
	})
	if results[0].Code+results[1].Code != 609 || (results[0].Code != 200 && results[1].Code != 200) {
		t.Fatalf("rename collision returned %d and %d", results[0].Code, results[1].Code)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM projects WHERE organization_id=$1 AND name='shared display'`, f.orgID).Scan(&count); err != nil || count != 1 {
		t.Fatal("two writes occupied the same display name", err)
	}

	var winner workspaceReceipt
	for _, res := range results {
		if res.Code == 200 {
			decodeInto(t, res, &winner)
		}
	}
	loser := pID
	if winner.ID == pID {
		loser = other.ID
	}
	loserPanel := "/orgs/" + i64(f.orgID) + "/projects/" + i64(loser)
	if w := postForm(t, f.h, loserPanel+"/rename", owner, url.Values{"name": {"shared display"}}); w.Code != 303 {
		t.Fatalf("panel duplicate rename status %d", w.Code)
	}
	var matches api.WorkspaceSearch
	decodeInto(t, linkREST(h, token, "GET", "/workspace/search?q=shared+display", ""), &matches)
	if len(matches.Matches) != 2 || matches.Matches[0].ID == matches.Matches[1].ID {
		t.Fatal("ambiguous display names were conflated")
	}
	if w := post(token, "/projects", `{"name":"shared display"}`); w.Code != 409 {
		t.Fatalf("create with occupied label status %d", w.Code)
	}
	if w := post(token, "/projects/"+i64(winner.ID)+"/rename", fmt.Sprintf(`{"name":"unambiguous","expected_revision":%q}`, winner.Revision)); w.Code != 200 {
		t.Fatalf("stable ID could not disambiguate rename: %d", w.Code)
	}
	row, err := f.q.GetProject(ctx, loser)
	if err != nil || row.Name != "shared display" {
		t.Fatal("rename modified the wrong project", err)
	}
}

func TestWorkspaceEnvironmentCreateUsesPanelSlugWinner(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	token, _ := dbOperator(t, f)
	h := &linkEnv{h: f.h}
	var catalog api.WorkspaceCatalog
	decodeInto(t, linkREST(h, token, "GET", "/workspace", ""), &catalog)
	p := catalog.Projects[0]
	path := "/projects/" + i64(p.ID) + "/environments"
	owner := loginAs(t, f.q, "prov-owner@k.local")
	panelPath := "/orgs/" + i64(f.orgID) + path
	if w := postForm(t, f.h, panelPath, owner, url.Values{"name": {"Panel.Env"}}); w.Code != 303 {
		t.Fatalf("panel create %d", w.Code)
	}
	input := func(name string) string { return fmt.Sprintf(`{"name":%q,"expected_revision":%q}`, name, p.Revision) }
	var receipt workspaceReceipt
	decodeInto(t, linkREST(h, token, "POST", path, input("Panel.Env")), &receipt)
	if receipt.Created == nil || *receipt.Created || receipt.Slug != "panel-env" {
		t.Fatal("API did not reuse panel-created environment")
	}
	if w := linkREST(h, token, "POST", path, input("panel-env")); w.Code != 409 {
		t.Fatalf("different payload using panel slug = %d", w.Code)
	}
	// The same INSERT used by the panel can win while the API is waiting on its unique index.
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	row, err := f.q.WithTx(tx).CreateEnvironment(ctx, db.CreateEnvironmentParams{ProjectID: p.ID, Name: "Other Env", Slug: "other-env"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- linkREST(h, token, "POST", path, input(row.Name)) }()
	waitWorkspaceLock(t, pool, "CreateWorkspaceEnvironment")
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if w := <-done; w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.Created == nil || *receipt.Created || receipt.ID != row.ID {
		t.Fatal("the API did not read the concurrent INSERT winner")
	}
}

func TestWorkspaceRenameWaitAllowsCloneForeignKey(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	op, _ := dbOperator(t, f)
	h := &linkEnv{h: f.h}
	ctx := t.Context()
	var catalog api.WorkspaceCatalog
	decodeInto(t, linkREST(h, op, "GET", "/workspace", ""), &catalog)
	p := catalog.Projects[0]
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	// Take the same source locks as clone publication without provisioning any resources.
	if _, err := tx.Exec(ctx, `SELECT e.id FROM environments e JOIN projects p ON p.id=e.project_id WHERE e.id=$1 AND p.id=$2 AND p.organization_id=$3 FOR SHARE OF e,p`, f.envID, p.ID, f.orgID); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		done <- linkREST(h, op, "POST", "/projects/"+i64(p.ID)+"/rename", fmt.Sprintf(`{"name":"new display","expected_revision":%q}`, p.Revision)).Code
	}()
	waitWorkspaceLock(t, pool, "LockWorkspaceProject")
	if _, err := f.q.WithTx(tx).CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: f.orgID, Engine: "redis", Name: "clone database configuration", AppName: "clone-db-fixture", Image: "redis:7"}); err != nil {
		t.Fatal("workspace org lock blocked a clone's organization FK", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 200 {
		t.Fatalf("rename did not resume after clone's project lock: %d", code)
	}
}
