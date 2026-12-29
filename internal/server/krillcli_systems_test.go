package server_test

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
)

func TestKrillCLISystemsParity(t *testing.T) {
	f, pool := newProvisionServer(t, nil)
	op, _ := dbOperator(t, f)
	if _, err := pool.Exec(t.Context(), `UPDATE api_tokens SET created_at=now()-interval '1 year' WHERE org_id=$1`, f.orgID); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(f.h)
	t.Cleanup(ts.Close)
	cli := buildCLI(t, t.TempDir())
	h := &linkEnv{h: f.h}
	call := linkMCP(t, h, op)
	env := i64(f.envID)
	envArg := `{"environment_id":` + env + `}`
	environment, err := f.q.GetEnvironment(t.Context(), f.envID)
	if err != nil {
		t.Fatal(err)
	}
	project := i64(environment.ProjectID)
	if _, err := f.q.CreateProject(t.Context(), db.CreateProjectParams{OrganizationID: f.orgID, Name: "unselected-project", Slug: "unselected-project"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, tool, args string
		cmd              []string
	}{
		{"/environments/" + env + "/schema", "krill_environment_schema", envArg, []string{"environment-schema", env}},
		{"/environments/" + env + "/systems", "krill_list_systems", envArg, []string{"systems", env}},
		{"/topology", "krill_topology", `{}`, []string{"topology"}},
		{"/topology?project_id=" + project, "krill_topology", `{"project_id":` + project + `}`, []string{"topology", "--project-id=0" + project}},
	} {
		w := linkREST(h, f.readTok, "GET", tc.path, "")
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("read %s returned %d", tc.path, w.Code)
		}
		text, failed := call(tc.tool, tc.args)
		if failed {
			t.Fatal(tc.tool, text)
		}
		var want any
		for _, raw := range [][]byte{w.Body.Bytes(), []byte(text), cli(t, ts.URL, f.readTok, "", 0, tc.cmd...)} {
			var got any
			if err := json.Unmarshal(raw, &got); err != nil || (want != nil && !reflect.DeepEqual(got, want)) {
				t.Fatalf("parity failed for %s: %s", tc.tool, raw)
			}
			want = got
		}
	}
	var initial api.EnvironmentSystems
	decodeInto(t, linkREST(h, f.readTok, "GET", "/environments/"+env+"/systems", ""), &initial)
	input := fmt.Sprintf(`{"environment_id":%s,"name":"review group","expected_revision":%q}`, env, initial.Revision)
	text, failed := call("krill_create_system", input)
	if failed {
		t.Fatal(text)
	}
	var created api.SystemChangeResult
	if err := json.Unmarshal([]byte(text), &created); err != nil || !created.Changed {
		t.Fatalf("MCP create failed: %s", text)
	}
	raw := cli(t, ts.URL, op, "", 0, "rename-system", env, i64(created.SystemID), "renamed", "--expected-revision", created.Revision)
	var renamed api.SystemChangeResult
	if err := json.Unmarshal(raw, &renamed); err != nil || !renamed.Changed || renamed.SystemID != created.SystemID {
		t.Fatalf("CLI rename failed: %s", raw)
	}
	parseChange := func(raw []byte, target int64) api.SystemChangeResult {
		t.Helper()
		var out api.SystemChangeResult
		if err := json.Unmarshal(raw, &out); err != nil || !out.Changed || len(out.Revision) != 64 || (target > 0 && out.SystemID != target) {
			t.Fatalf("invalid grouping change receipt: %s", raw)
		}
		return out
	}
	destination := parseChange(cli(t, ts.URL, op, "", 0, "create-system", env, "destination", "--expected-revision", renamed.Revision), 0)
	current := destination.Revision
	app, sourceID, destinationID := i64(f.appID), i64(created.SystemID), i64(destination.SystemID)
	for _, step := range []struct {
		operation                       string
		viaCLI                          bool
		target, source, membershipAfter int64
	}{
		{"add", true, created.SystemID, 0, created.SystemID},
		{"move", false, destination.SystemID, created.SystemID, destination.SystemID},
		{"remove", true, destination.SystemID, 0, 0},
		{"add", false, created.SystemID, 0, created.SystemID},
		{"move", true, destination.SystemID, created.SystemID, destination.SystemID},
		{"remove", false, destination.SystemID, 0, 0},
	} {
		var out api.SystemChangeResult
		if step.viaCLI {
			argv := []string{step.operation + "-system-app", env, i64(step.target), app}
			if step.operation == "move" {
				argv = append(argv, sourceID)
				cli(t, ts.URL, op, "", 3, "move-system-app", env, sourceID, app, destinationID, "--expected-revision", current)
			}
			out = parseChange(cli(t, ts.URL, op, "", 0, append(argv, "--expected-revision", current)...), step.target)
		} else {
			args := map[string]any{"environment_id": f.envID, "system_id": step.target, "application_id": f.appID, "expected_revision": current}
			if step.source != 0 {
				args["source_system_id"] = step.source
			}
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			text, failed := call("krill_"+step.operation+"_system_app", string(raw))
			if failed {
				t.Fatal(text)
			}
			out = parseChange([]byte(text), step.target)
		}
		members, err := f.q.ListSystemMembersByEnvironment(t.Context(), f.envID)
		if err != nil || (step.membershipAfter == 0 && len(members) != 0) || (step.membershipAfter != 0 && (len(members) != 1 || members[0].ApplicationID != f.appID || members[0].SystemID != step.membershipAfter)) {
			t.Fatalf("%s membership: %+v (%v)", step.operation, members, err)
		}
		current = out.Revision
	}
	for _, tok := range []string{f.readTok, f.writeTok, f.provTok} {
		cli(t, ts.URL, tok, "", 6, "create-system", env, "denied", "--expected-revision", current)
		if text, failed := linkMCP(t, h, tok)("krill_create_system", input); !failed || !strings.HasPrefix(text, "forbidden:") {
			t.Fatal("MCP allowed an old non-operator token to write")
		}
	}
	cli(t, ts.URL, op, "", 2, "delete-system", env, i64(created.SystemID), "--expected-revision", current)
	raw = cli(t, ts.URL, op, "", 0, "delete-system", env, i64(created.SystemID), "--expected-revision", current, "--confirm")
	var deleted api.SystemChangeResult
	if err := json.Unmarshal(raw, &deleted); err != nil || !deleted.Changed {
		t.Fatalf("CLI delete failed: %s", raw)
	}

	for _, mode := range []struct {
		name string
		h    *linkEnv
	}{
		{"fixed", &linkEnv{h: server.InstalledIngressHTTP(pool, nil, &server.ClientIngressBackends{Config: config.Config{AgentAPIEnabled: true}}, panel.Tokens{}, api.NewService(f.q, nil, nil))}},
		{"return", &linkEnv{h: server.IngressReturnHTTP(pool, config.Config{AgentAPIEnabled: true}, api.NewService(f.q, nil, nil))}},
		{"disabled", &linkEnv{h: server.New(config.Config{}, nil, nil, f.q, nil, nil, nil, nil).Router()}},
	} {
		if w := linkREST(mode.h, op, "GET", "/topology", ""); w.Code != 404 {
			t.Fatalf("%s topology: %d", mode.name, w.Code)
		}
		status := 423
		if mode.name == "disabled" {
			status = 404
		}
		if w := linkREST(mode.h, op, "POST", "/systems/create", input); w.Code != status {
			t.Fatalf("%s create: %d", mode.name, w.Code)
		}
		init := httptest.NewRecorder()
		mode.h.h.ServeHTTP(init, mcpRequest("/mcp", mcpInitializeBody, op, ""))
		if mode.name == "disabled" {
			if init.Code != 404 {
				t.Fatalf("disabled MCP initialized: %d", init.Code)
			}
			continue
		}
		session := init.Header().Get("Mcp-Session-Id")
		if init.Code != 200 || session == "" {
			t.Fatalf("%s MCP did not initialize: %d", mode.name, init.Code)
		}
		list := httptest.NewRecorder()
		mode.h.h.ServeHTTP(list, mcpRequest("/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, op, session))
		var listed mcpRPCEnvelope
		var tools struct {
			Tools []struct{ Name string }
		}
		if list.Code != 200 || json.Unmarshal(list.Body.Bytes(), &listed) != nil || listed.Error != nil || json.Unmarshal(listed.Result, &tools) != nil || len(tools.Tools) == 0 {
			t.Fatalf("%s MCP did not list its allowed tools", mode.name)
		}
		for _, tool := range tools.Tools {
			if strings.Contains(tool.Name, "system") || tool.Name == "krill_environment_schema" || tool.Name == "krill_topology" {
				t.Fatalf("%s unexpectedly registers %s", mode.name, tool.Name)
			}
		}
		probe := httptest.NewRecorder()
		mode.h.h.ServeHTTP(probe, mcpRequest("/mcp", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"krill_create_system","arguments":`+input+`}}`, op, session))
		var envelope mcpRPCEnvelope
		if err := json.Unmarshal(probe.Body.Bytes(), &envelope); err != nil || (envelope.Error == nil && !strings.Contains(string(envelope.Result), `"isError":true`)) {
			t.Fatalf("%s MCP did not refuse the mutation", mode.name)
		}
		closeReq := mcpRequest("/mcp", "", op, session)
		closeReq.Method = "DELETE"
		mode.h.h.ServeHTTP(httptest.NewRecorder(), closeReq)
	}
}
