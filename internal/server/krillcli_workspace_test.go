package server_test

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/org"
)

type workspaceProject struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Slug         string `json:"slug"`
	Revision     string `json:"revision"`
	Environments []struct {
		ID   int64    `json:"id"`
		Path []string `json:"path"`
	} `json:"environments"`
}

type workspaceReceipt struct {
	ID        int64    `json:"id"`
	ProjectID int64    `json:"project_id"`
	Slug      string   `json:"slug"`
	Revision  string   `json:"revision"`
	Created   *bool    `json:"created"`
	Changed   *bool    `json:"changed"`
	Path      []string `json:"path"`
}

func TestKrillCLIWorkspaceCatalog(t *testing.T) {
	f, _ := newProvisionServer(t, nil)
	h := &linkEnv{h: f.h}
	orgs := org.NewService(f.q)
	empty, err := orgs.CreateProject(t.Context(), f.orgID, `Métal %_\`, "description-canary")
	if err != nil {
		t.Fatal(err)
	}
	for _, decoy := range []string{`Métal foo_\`, `Métal %z\`} {
		if _, err := orgs.CreateProject(t.Context(), f.orgID, decoy, ""); err != nil {
			t.Fatal(err)
		}
	}
	other, err := orgs.CreateProject(t.Context(), f.orgID, "other", "")
	if err != nil {
		t.Fatal(err)
	}
	otherEnv, err := orgs.CreateEnvironment(t.Context(), other.ID, "prod")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.q.CreateLogicalDatabase(t.Context(), db.CreateLogicalDatabaseParams{EnvironmentID: f.envID, InstanceID: f.instID, Name: "parity-db", DbName: "hidden-parity-db", Username: "role", Password: "fixture"}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(f.h)
	t.Cleanup(ts.Close)
	cli := buildCLI(t, t.TempDir())
	call := linkMCP(t, h, f.readTok)
	for _, tc := range []struct {
		path, tool, args string
		argv             []string
	}{
		{"/workspace", "krill_workspace", `{}`, []string{"workspace"}},
		{"/workspace?project_id=" + i64(empty.ID), "krill_workspace", `{"project_id":` + i64(empty.ID) + `}`, []string{"workspace", "--project-id", i64(empty.ID)}},
		{"/workspace/search?q=" + url.QueryEscape(`MÉTAL %_\`), "krill_workspace_search", `{"q":"MÉTAL %_\\"}`, []string{"workspace-search", `MÉTAL %_\`}},
		{"/workspace/search?q=parity-db", "krill_workspace_search", `{"q":"parity-db"}`, []string{"workspace-search", "parity-db"}},
	} {
		w := linkREST(h, f.readTok, "GET", tc.path, "")
		if w.Code != 200 {
			t.Fatalf("GET %s = %d; want 200", tc.path, w.Code)
		}
		if strings.Contains(w.Body.String(), "description-canary") {
			t.Fatal("catalog exposed description")
		}
		if tc.path == "/workspace/search?q=parity-db" && !strings.Contains(w.Body.String(), `"server_id":`+i64(f.instID)) {
			t.Fatal("search dropped the logical database's server ID")
		}
		if tc.path == "/workspace/search?q="+url.QueryEscape(`MÉTAL %_\`) {
			var result api.WorkspaceSearch
			decodeInto(t, w, &result)
			want := []api.WorkspaceMatch{{Kind: "project", ID: empty.ID, ProjectID: empty.ID, Name: `Métal %_\`, Path: []string{`Métal %_\`}}}
			if !reflect.DeepEqual(result.Matches, want) {
				t.Fatal("search did not match only the literal Unicode name")
			}
		}
		text, failed := call(tc.tool, tc.args)
		if failed {
			t.Fatal(tc.tool, text)
		}
		var want any
		if err := json.Unmarshal(w.Body.Bytes(), &want); err != nil {
			t.Fatal(err)
		}
		for _, data := range [][]byte{[]byte(text), cli(t, ts.URL, f.readTok, "", 0, tc.argv...)} {
			var got any
			if err := json.Unmarshal(data, &got); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("%s transports disagree", tc.tool)
			}
		}
	}
	var catalog struct {
		Projects []workspaceProject `json:"projects"`
	}
	decodeInto(t, linkREST(h, f.readTok, "GET", "/workspace?project_id="+i64(empty.ID), ""), &catalog)
	if len(catalog.Projects) != 1 || catalog.Projects[0].ID != empty.ID || catalog.Projects[0].Environments == nil || len(catalog.Projects[0].Environments) != 0 || catalog.Projects[0].Revision == "" {
		t.Fatal("filtered catalog lost the empty project or its revision")
	}
	var hits struct {
		Matches []struct {
			Kind string
			ID   int64
		} `json:"matches"`
	}
	decodeInto(t, linkREST(h, f.readTok, "GET", "/workspace/search?q=prod", ""), &hits)
	if len(hits.Matches) != 2 || hits.Matches[0].Kind != "environment" || hits.Matches[0].ID != f.envID || hits.Matches[1].Kind != "environment" || hits.Matches[1].ID != otherEnv.ID {
		t.Fatal("search dropped or conflated names in different projects")
	}
	for _, path := range []string{"/workspace?project_id=999999", "/workspace/search?project_id=999999&q=prod"} {
		if got := linkREST(h, f.readTok, "GET", path, "").Code; got != 404 {
			t.Fatalf("missing project status %d", got)
		}
	}
	if got := linkREST(h, f.readTok, "GET", "/workspace?project_id=1&project_id=2", "").Code; got != 400 {
		t.Fatalf("duplicate filter status %d", got)
	}
}

func TestKrillCLIWorkspaceChanges(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	h := &linkEnv{h: f.h}
	op, m := dbOperator(t, f)
	if _, err := pool.Exec(t.Context(), `UPDATE api_tokens SET created_at=now()-interval '1 year' WHERE org_id=$1`, f.orgID); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(f.h)
	t.Cleanup(ts.Close)
	cli := buildCLI(t, t.TempDir())
	call := linkMCP(t, h, op)
	mcpReceipt := func(tool, args string) workspaceReceipt {
		t.Helper()
		text, failed := call(tool, args)
		var result workspaceReceipt
		if failed || json.Unmarshal([]byte(text), &result) != nil {
			t.Fatalf("%s did not return a workspace receipt", tool)
		}
		return result
	}
	const input = `{"name":"New.Project","description":"notes-canary"}`
	var first workspaceReceipt
	if err := json.Unmarshal(cli(t, ts.URL, op, "notes-canary", 0, "create-project", "New.Project", "--description-file", "-"), &first); err != nil || first.Created == nil || !*first.Created || first.Slug != "new-project" || first.Revision == "" {
		t.Fatal("invalid creation receipt", err)
	}
	var replay workspaceReceipt
	decodeInto(t, linkREST(h, op, "POST", "/projects", input), &replay)
	if replay.Created == nil || *replay.Created || replay.ID != first.ID {
		t.Fatal("identical create did not reuse project")
	}
	if got := mcpReceipt("krill_create_project", input); !reflect.DeepEqual(got, replay) {
		t.Fatal("MCP project replay disagreed with REST")
	}
	p, err := f.q.GetProject(t.Context(), first.ID)
	if err != nil || p.Description != "notes-canary" {
		t.Fatal("description was not persisted", err)
	}
	path := "/projects/" + i64(first.ID)
	args := fmt.Sprintf(`{"project_id":%d,"name":"sandbox","expected_revision":%q}`, first.ID, first.Revision)
	var env workspaceReceipt
	text, failed := call("krill_create_environment", args)
	if failed || json.Unmarshal([]byte(text), &env) != nil || env.Created == nil || !*env.Created || env.ProjectID != first.ID {
		t.Fatal("MCP did not create environment", text)
	}
	var envReplay workspaceReceipt
	decodeInto(t, linkREST(h, op, "POST", path+"/environments", fmt.Sprintf(`{"name":"sandbox","expected_revision":%q}`, first.Revision)), &envReplay)
	if envReplay.Created == nil || *envReplay.Created || envReplay.ID != env.ID {
		t.Fatal("duplicate environment creation")
	}
	var staging workspaceReceipt
	if err := json.Unmarshal(cli(t, ts.URL, op, "", 0, "create-environment", i64(first.ID), "staging", "--expected-revision", first.Revision), &staging); err != nil ||
		staging.ID <= 0 || staging.ID == env.ID || staging.ProjectID != first.ID || staging.Created == nil || !*staging.Created ||
		staging.Slug != "staging" || staging.Revision != first.Revision || !reflect.DeepEqual(staging.Path, []string{"New.Project", "staging"}) {
		t.Fatal("invalid CLI environment creation receipt", err)
	}
	var changed workspaceReceipt
	if err := json.Unmarshal(cli(t, ts.URL, op, "", 0, "rename-project", i64(first.ID), "Renamed", "--expected-revision", first.Revision), &changed); err != nil || changed.Changed == nil || !*changed.Changed || changed.ID != first.ID || changed.Slug != first.Slug || changed.Revision == first.Revision || !reflect.DeepEqual(changed.Path, []string{"Renamed"}) {
		t.Fatal("invalid rename receipt", err)
	}
	mcpRename := func(name, revision string) string {
		return fmt.Sprintf(`{"project_id":%d,"name":%q,"expected_revision":%q}`, first.ID, name, revision)
	}
	const finalName = "Renamed / MCP"
	final := mcpReceipt("krill_rename_project", mcpRename(finalName, changed.Revision))
	if final.Changed == nil || !*final.Changed || final.ID != first.ID || final.ProjectID != first.ID || final.Slug != first.Slug ||
		final.Revision == "" || final.Revision == changed.Revision || !reflect.DeepEqual(final.Path, []string{finalName}) {
		t.Fatal("invalid MCP rename receipt")
	}
	noop := mcpReceipt("krill_rename_project", mcpRename(finalName, final.Revision))
	if noop.Changed == nil || *noop.Changed || noop.ID != final.ID || noop.Revision != final.Revision || !reflect.DeepEqual(noop.Path, final.Path) {
		t.Fatal("MCP no-op changed the project or its revision")
	}
	p, err = f.q.GetProject(t.Context(), final.ID)
	if err != nil || p.Name != finalName || p.Slug != first.Slug || p.Description != "notes-canary" {
		t.Fatal("rename did not preserve the project identity and description", err)
	}
	var catalog struct {
		Projects []workspaceProject `json:"projects"`
	}
	decodeInto(t, linkREST(h, op, "GET", "/workspace?project_id="+i64(final.ID), ""), &catalog)
	if len(catalog.Projects) != 1 || len(catalog.Projects[0].Environments) != 2 || catalog.Projects[0].Revision != final.Revision {
		t.Fatal("renamed project's catalog is incomplete")
	}
	wantPaths := map[int64][]string{env.ID: {finalName, "sandbox"}, staging.ID: {finalName, "staging"}}
	for _, item := range catalog.Projects[0].Environments {
		if !reflect.DeepEqual(item.Path, wantPaths[item.ID]) {
			t.Fatal("catalog changed an environment ID or retained an old path")
		}
		delete(wantPaths, item.ID)
	}
	stale := fmt.Sprintf(`{"name":"Stale","expected_revision":%q}`, first.Revision)
	if w := linkREST(h, op, "POST", path+"/rename", stale); w.Code != 409 {
		t.Fatalf("stale rename = %d", w.Code)
	}
	cli(t, ts.URL, op, "", 3, "rename-project", i64(first.ID), "Stale", "--expected-revision", first.Revision)
	if msg, failed := call("krill_rename_project", mcpRename("Stale", first.Revision)); !failed || !strings.HasPrefix(msg, "conflict:") {
		t.Fatal("MCP accepted stale revision or returned the wrong error")
	}
	for _, tok := range []string{f.readTok, f.writeTok, f.provTok} {
		if w := linkREST(h, tok, "POST", "/projects/999999/rename", `{`); w.Code != 403 {
			t.Fatalf("nonoperator request revealed target or input: %d", w.Code)
		}
	}
	if w := linkREST(h, "", "POST", "/projects", input); w.Code != 401 {
		t.Fatalf("anonymous write = %d", w.Code)
	}
	if w := linkREST(h, op, "POST", "/projects/999999/rename", stale); w.Code != 404 {
		t.Fatalf("missing target = %d", w.Code)
	}
	if _, err := pool.Exec(t.Context(), `UPDATE members SET role='member' WHERE id=$1`, m.ID); err != nil {
		t.Fatal(err)
	}
	if msg, failed := call("krill_rename_project", mcpRename("Forbidden", final.Revision)); !failed || !strings.HasPrefix(msg, "unauthorized:") {
		t.Fatal("existing MCP session retained write access")
	}
	if msg, refused := call("krill_workspace", `{}`); !refused || !strings.HasPrefix(msg, "unauthorized:") {
		t.Fatal("old PAT remained valid for reads")
	}
	if w := linkREST(h, f.readTok, "GET", "/workspace", ""); w.Code != 200 {
		t.Fatalf("same ordinary read PAT after demotion: %d", w.Code)
	}
}

func TestKrillCLIWorkspaceLongReceipt(t *testing.T) {
	f, _ := newProvisionServer(t, nil)
	token, _ := dbOperator(t, f)
	ts := httptest.NewServer(f.h)
	defer ts.Close()
	cli := buildCLI(t, t.TempDir())
	name := "long " + strings.Repeat("é", 20000)
	raw := cli(t, ts.URL, token, "", 0, "create-project", name)
	var receipt workspaceReceipt
	if len(raw) <= 64<<10 || json.Unmarshal(raw, &receipt) != nil || receipt.ID <= 0 || receipt.Slug != "long" {
		t.Fatal("CLI rejected or lost a valid receipt larger than the request limit")
	}
	row, err := f.q.GetProject(t.Context(), receipt.ID)
	if err != nil || row.Name != name {
		t.Fatal("large receipt did not identify the saved project", err)
	}
	p, err := org.NewService(f.q).CreateProject(t.Context(), f.orgID, "legacy "+strings.Repeat("<", 180000), "")
	if err != nil {
		t.Fatal(err)
	}
	h := &linkEnv{h: f.h}
	path := "/projects/" + i64(p.ID) + "/environments"
	var catalog struct {
		Projects []workspaceProject `json:"projects"`
	}
	decodeInto(t, linkREST(h, token, "GET", "/workspace?project_id="+i64(p.ID), ""), &catalog)
	input := fmt.Sprintf(`{"name":"too large a path","expected_revision":%q}`, catalog.Projects[0].Revision)
	if w := linkREST(h, token, "POST", path, input); w.Code != 400 {
		t.Fatalf("write with unreturnable receipt = %d", w.Code)
	}
	if envs, err := f.q.ListEnvironments(t.Context(), p.ID); err != nil || len(envs) != 0 {
		t.Fatal("write with an oversized receipt was committed", err)
	}
}
