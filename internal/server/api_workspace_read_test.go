package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/org"
)

func TestWorkspaceSearchOnlyVisibleNamesAndChains(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	h := &linkEnv{h: f.h}
	ctx := t.Context()
	orgs := org.NewService(f.q)
	outside := mkUser(t, f.q, "outside@example.test")
	foreign, err := orgs.CreateOrg(ctx, outside, "Outside")
	if err != nil {
		t.Fatal(err)
	}
	foreignToken := issueAPIToken(t, f.q, outside, foreign.ID, api.LevelRead)
	var empty api.WorkspaceCatalog
	decodeInto(t, linkREST(h, foreignToken, "GET", "/workspace", ""), &empty)
	if empty.OrganizationID != foreign.ID || empty.ProjectCount != 0 || empty.Projects == nil || len(empty.Projects) != 0 {
		t.Fatal("empty organization returned the wrong catalog")
	}
	fp, err := orgs.CreateProject(ctx, foreign.ID, "Foreign", "")
	if err != nil {
		t.Fatal(err)
	}
	if w := linkREST(h, f.readTok, "GET", "/workspace?project_id="+i64(fp.ID), ""); w.Code != 404 {
		t.Fatalf("foreign project status %d", w.Code)
	}

	foreignServer, err := f.q.CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: foreign.ID, Name: "foreign-needle", Engine: "postgres", AppName: "foreign-fixture", Image: "postgres:16"})
	if err != nil {
		t.Fatal(err)
	}
	var ownServer int64
	if err := pool.QueryRow(ctx, `INSERT INTO db_instances (organization_id,name,engine,app_name,image,superuser_password) VALUES ($1,'needle-server','minio','local-minio','minio','root-canary') RETURNING id`, f.orgID).Scan(&ownServer); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO s3_buckets (instance_id,environment_id,name,access_key,secret_key) VALUES ($1,$3,'needle-bucket','access-canary','secret-canary'),($2,$3,'broken-needle','access-canary','secret-canary')`, ownServer, foreignServer.ID, f.envID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO logical_databases (instance_id,environment_id,name,db_name,username,password) VALUES ($1,$3,'needle-db','hidden-db','role-canary','password-canary'),($2,$3,'broken-needle','private-db','role-canary','password-canary')`, f.instID, foreignServer.ID, f.envID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE applications SET name='needle-app',status='running',env_text='KEY=metadata-canary' WHERE id=$1`, f.appID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.q.CreateSystem(ctx, db.CreateSystemParams{EnvironmentID: f.envID, Name: "needle-group"}); err != nil {
		t.Fatal(err)
	}
	w := linkREST(h, f.readTok, "GET", "/workspace/search?q=needle", "")
	var search api.WorkspaceSearch
	decodeInto(t, w, &search)
	want := map[string]string{"app": "needle-app", "bucket": "needle-bucket", "database_server": "needle-server", "logical_database": "needle-db", "system": "needle-group"}
	if len(search.Matches) != len(want) {
		t.Fatalf("search returned %d matches; want %d", len(search.Matches), len(want))
	}
	for _, match := range search.Matches {
		if want[match.Kind] != match.Name || match.ID <= 0 {
			t.Fatalf("unexpected search kind %s", match.Kind)
		}
		if match.Kind == "logical_database" && match.ServerID != f.instID || match.Kind == "bucket" && match.ServerID != ownServer {
			t.Fatalf("wrong server for result kind %s", match.Kind)
		}
		delete(want, match.Kind)
	}
	var hidden api.WorkspaceSearch
	decodeInto(t, linkREST(h, f.readTok, "GET", "/workspace/search?q=hidden-db", ""), &hidden)
	if hidden.Matches == nil || len(hidden.Matches) != 0 {
		t.Fatal("technical DB name affected search")
	}
	w2 := linkREST(h, f.readTok, "GET", "/workspace", "")
	var catalog api.WorkspaceCatalog
	decodeInto(t, w2, &catalog)
	if catalog.ProjectCount != 1 || catalog.EnvironmentCount != 1 || catalog.Applications != 1 || catalog.Databases != 1 || catalog.Buckets != 1 || catalog.Systems != 1 {
		t.Fatal("incorrect counts for own hierarchy")
	}
	if len(catalog.Projects) != 1 || len(catalog.Projects[0].Environments) != 1 || catalog.Projects[0].Environments[0].AppStatuses.Running != 1 {
		t.Fatal("stored status not returned")
	}
	for _, raw := range []string{w.Body.String(), w2.Body.String()} {
		for _, hidden := range []string{"canary", "hidden-db", "broken-needle", "foreign-needle", "/orgs/", "hostname", "row_version", "env_text"} {
			if strings.Contains(raw, hidden) {
				t.Errorf("response exposed %s", hidden)
			}
		}
	}
}

func TestWorkspaceMCPSearchAdvertisesSelectors(t *testing.T) {
	f, _ := newProvisionServer(t, nil)
	init := httptest.NewRecorder()
	f.h.ServeHTTP(init, mcpRequest("/mcp", mcpInitializeBody, f.readTok, ""))
	sid := init.Header().Get("Mcp-Session-Id")
	if init.Code != http.StatusOK || sid == "" {
		t.Fatal("could not initialize workspace MCP session")
	}
	t.Cleanup(func() {
		r := mcpRequest("/mcp", "", f.readTok, sid)
		r.Method = http.MethodDelete
		f.h.ServeHTTP(httptest.NewRecorder(), r)
	})
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, mcpRequest("/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, f.readTok, sid))
	var envelope mcpRPCEnvelope
	var list struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &envelope) != nil || envelope.Error != nil || json.Unmarshal(envelope.Result, &list) != nil {
		t.Fatal("invalid tools/list response")
	}
	for _, tool := range list.Tools {
		if tool.Name == "krill_workspace_search" {
			var schema struct {
				Properties map[string]struct{ Type string } `json:"properties"`
			}
			if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
				t.Fatal("invalid workspace search schema", err)
			}
			props := schema.Properties
			if props["q"].Type != "string" || props["project_id"].Type != "integer" {
				t.Fatal("workspace search does not advertise a string query and an integer project filter")
			}
			return
		}
	}
	t.Fatal("tools/list omitted workspace search")
}

func TestWorkspaceMCPFilterAndMetadataBoundary(t *testing.T) {
	f, _ := newProvisionServer(t, nil)
	call := linkMCP(t, &linkEnv{h: f.h}, f.readTok)
	for _, args := range []string{`{"project_id":1,"project_id":2}`, `{"project_id":null}`, `{"project_id":0}`, `{"project_id":1.0}`, `{"q":"\ud800"}`, `{"settings":true}`} {
		if text, failed := call("krill_workspace_search", args); !failed || !strings.HasPrefix(text, "invalid:") {
			t.Error("accepted invalid search arguments")
		}
	}
	var out api.WorkspaceCatalog
	text, failed := call("krill_workspace", `{}`)
	if failed || json.Unmarshal([]byte(text), &out) != nil || out.ProjectCount != 1 {
		t.Fatal("MCP catalog was not available to a reader")
	}
}
