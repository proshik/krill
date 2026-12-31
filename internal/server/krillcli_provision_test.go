package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/dbservice"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/hostshare"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

func newProvisionServer(t *testing.T, eng docker.Engine) (provisionFixture, *pgxpool.Pool) {
	t.Helper()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	hub := deploy.NewLogHub()
	dep := deploy.New(eng, noopBuilder{}, deploy.NewDBStore(q, pool), hub, "test")
	t.Cleanup(dep.Stop)
	cfg := config.Config{AgentAPIEnabled: true, BaseDomain: "example.test"}
	s := server.New(cfg, auth.NewService(q), orgs, q, dep, eng, hub, dbservice.New(eng, dbservice.NewDBStore(q), hub, "test"))
	s.SetHostShare(hostshare.NewStore(pool))
	s.SetAPI(api.NewAuthenticator(q, orgs), api.NewService(q, eng, dep))
	return seedProvisionOn(t, s.Router(), q, orgs), pool
}

func TestKrillCLISurfaceProvision(t *testing.T) {
	ctx := t.Context()
	run := buildCLI(t, t.TempDir())
	f, pool := newProvisionServer(t, noopEngine{})
	ts := httptest.NewServer(f.h)
	t.Cleanup(ts.Close)
	e := &linkEnv{h: f.h}
	call := linkMCP(t, e, f.provTok)
	reg, err := f.q.CreateRegistry(ctx, db.CreateRegistryParams{OrganizationID: f.orgID, Name: "images", RegistryUrl: "registry.example.test", Username: "test", Password: secret.Enc("write-canary")})
	if err != nil {
		t.Fatal(err)
	}
	const host = "shared.example.test"
	decodeInto(t, provCall(t, f.h, f.provTok, "/api/v1/apps/proj/prod/web/domains", `{"host":"shared.example.test","tls":true,"exposed":true}`), &api.DomainResult{})

	type operation struct {
		args                        []string
		route, body, tool, selector string
	}
	createDB := operation{[]string{"create-database", f.envPath, "store", "--db-server", i64(f.instID), "--db-name", "bot_data", "--username", "bot_owner"},
		"/environments/proj/prod/databases", `{"name":"store","server":"main","db_name":"bot_data","username":"bot_owner"}`, "krill_create_database", `"environment":"proj/prod"`}
	createApp := operation{[]string{"create-app", f.envPath, "bot", "--image", "registry.example.test/bot", "--tag", "v1", "--port", "8080", "--registry", "images", "--domain", "bot.example.test", "--tls", "--exposed", "--path", "/start"},
		"/environments/proj/prod/apps", `{"name":"bot","image":"registry.example.test/bot","tag":"v1","port":8080,"registry":"images","domain":{"host":"bot.example.test","tls":true,"exposed":true,"paths":["/start"]}}`, "krill_create_app", `"environment":"proj/prod"`}
	addDomain := operation{[]string{"add-domain", "proj/prod/bot", host, "--exposed", "--path", "/bot/", "--path", "/hook"},
		"/apps/proj/prod/bot/domains", `{"host":"shared.example.test","exposed":true,"paths":["/bot","/hook"]}`, "krill_add_domain", `"app":"proj/prod/bot"`}
	linkDB := operation{[]string{"link-database", "proj/prod/bot", "DATABASE_URL", "--database", "store", "--scheme", "postgresql"},
		"/apps/proj/prod/bot/db-links", `{"var":"DATABASE_URL","database":"store","scheme":"postgresql"}`, "krill_link_database", `"app":"proj/prod/bot"`}
	ops := []operation{createDB, createApp, addDomain, linkDB}
	arguments := func(op operation) string { return "{" + op.selector + "," + op.body[1:] }

	create := func(op operation) int64 {
		t.Helper()
		first := run(t, ts.URL, f.provTok, "", 0, op.args...)
		var receipt struct {
			ID      int64
			Created bool
		}
		var want map[string]any
		if json.Unmarshal(first, &receipt) != nil || receipt.ID <= 0 || !receipt.Created || json.Unmarshal(first, &want) != nil {
			t.Fatalf("%s: invalid creation receipt", op.tool)
		}
		want["created"] = false
		w := linkREST(e, f.provTok, "POST", op.route, op.body)
		text, failed := call(op.tool, arguments(op))
		if failed || w.Code != 200 {
			t.Fatalf("%s: repeat failed (REST %d, MCP error %t)", op.tool, w.Code, failed)
		}
		for via, raw := range map[string][]byte{"REST": w.Body.Bytes(), "MCP": []byte(text), "CLI": run(t, ts.URL, f.provTok, "", 0, op.args...)} {
			var got map[string]any
			if json.Unmarshal(raw, &got) != nil || !reflect.DeepEqual(want, got) {
				t.Fatalf("%s: %s did not return the identical resource with created=false", op.tool, via)
			}
		}
		return receipt.ID
	}
	dbID := create(createDB)
	appID := create(createApp)
	domainID := create(addDomain)
	linkID := create(linkDB)

	refused := func(op operation, status, exit int, code string) {
		t.Helper()
		w := linkREST(e, f.provTok, "POST", op.route, op.body)
		text, failed := call(op.tool, arguments(op))
		var problem struct{ Code string }
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &problem) != nil || problem.Code != code || !failed || !strings.HasPrefix(text, code+":") {
			t.Fatalf("%s: expected %d %s, got HTTP %d and MCP error=%t", op.tool, status, code, w.Code, failed)
		}
		run(t, ts.URL, f.provTok, "", exit, op.args...)
	}
	change := func(op operation, flag, old, value string) operation {
		op.args = append([]string{}, op.args...)
		for i, arg := range op.args {
			if arg == flag {
				op.args[i+1] = value
			}
		}
		op.body = strings.Replace(op.body, old, value, 1)
		return op
	}
	refused(change(createDB, "--username", "bot_owner", "other"), 409, 3, "conflict")
	refused(change(createApp, "--tag", "v1", "v2"), 409, 3, "conflict")
	insecure := addDomain
	insecure.args = append(insecure.args, "--tls=false")
	insecure.body = `{"tls":false,` + addDomain.body[1:]
	refused(insecure, 409, 3, "conflict")
	refused(change(linkDB, "--scheme", "postgresql", "postgres"), 409, 3, "conflict")
	refused(change(linkDB, "--database", "store", "missing"), 404, 2, "not_found")

	owner, err := f.q.GetUserByEmail(ctx, "prov-owner@k.local")
	if err != nil {
		t.Fatal(err)
	}
	setAdmin := func(value bool) {
		t.Helper()
		if err := f.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: owner.ID, IsAdmin: value}); err != nil {
			t.Fatal(err)
		}
	}
	setAdmin(true)
	operator := issueAPIToken(t, f.q, owner.ID, f.orgID, api.LevelOperator)
	cache := []string{"link-database", i64(appID), "CACHE_PASSWORD", "--db-server", "cache", "--field", "password"}
	var linked api.LinkResult
	if json.Unmarshal(run(t, ts.URL, operator, "", 0, cache...), &linked) != nil || !linked.Created || linked.Target != "cache" || linked.Field != "password" {
		t.Fatal("operator could not link a server field by app ID")
	}
	setAdmin(false)
	run(t, ts.URL, operator, "", 6, cache...)
	other := mkUser(t, f.q, "another@example.test")
	orgs := org.NewService(f.q)
	foreign, err := orgs.CreateOrg(ctx, other, "Foreign")
	if err != nil {
		t.Fatal(err)
	}
	foreignToken := issueAPIToken(t, f.q, other, foreign.ID, api.LevelProvision)
	for _, op := range ops {
		run(t, ts.URL, f.writeTok, "", 6, op.args...)
		run(t, ts.URL, foreignToken, "", 2, op.args...)
	}
	cfg := config.Config{AgentAPIEnabled: true}
	for mode, h := range map[string]http.Handler{
		"fixed":       server.InstalledIngressHTTP(pool, nil, &server.ClientIngressBackends{Config: cfg}, panel.Tokens{}, api.NewService(f.q, nil, nil)),
		"return-only": server.IngressReturnHTTP(pool, cfg, api.NewService(f.q, nil, nil)),
	} {
		t.Run(mode, func(t *testing.T) {
			locked := httptest.NewServer(h)
			defer locked.Close()
			sid := mcpInit(t, h, f.provTok)
			t.Cleanup(func() {
				r := mcpRequest("/mcp", "", f.provTok, sid)
				r.Method = http.MethodDelete
				h.ServeHTTP(httptest.NewRecorder(), r)
			})
			for _, op := range ops {
				rec := httptest.NewRecorder()
				body := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"` + op.tool + `","arguments":` + arguments(op) + `}}`
				h.ServeHTTP(rec, mcpRequest("/mcp", body, f.provTok, sid))
				var rpc mcpRPCEnvelope
				if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &rpc) != nil {
					t.Fatalf("%s: invalid MCP response", op.tool)
				}
				if mode == "fixed" {
					var result mcpToolResult
					if json.Unmarshal(rpc.Result, &result) != nil || !result.IsError || len(result.Content) != 1 || !strings.HasPrefix(result.Content[0].Text, "ingress_gateway_locked:") {
						t.Fatalf("%s: expected ingress lock", op.tool)
					}
				} else if rpc.Error == nil || len(rpc.Result) != 0 {
					t.Fatalf("%s: expected unknown MCP tool", op.tool)
				}
				if w := linkREST(&linkEnv{h: h}, f.provTok, "POST", op.route, op.body); w.Code != 423 {
					t.Fatalf("%s: expected 423, got %d", op.tool, w.Code)
				}
				run(t, locked.URL, f.provTok, "", 2, op.args...)
			}
		})
	}
	p, err := orgs.CreateProject(ctx, f.orgID, "another", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = orgs.CreateEnvironment(ctx, p.ID, "prod"); err != nil {
		t.Fatal(err)
	}
	if err = orgs.RenameProject(ctx, p.ID, "proj"); err != nil {
		t.Fatal(err)
	}
	refused(createApp, 400, 2, "invalid")
	refused(createDB, 400, 2, "invalid")
	member, err := f.q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: f.orgID, UserID: owner.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: member.ID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	for _, op := range ops {
		refused(op, 401, 6, "unauthorized")
	}
	f.provTok = issueAPIToken(t, f.q, owner.ID, f.orgID, api.LevelProvision)
	call = linkMCP(t, e, f.provTok)
	for _, op := range ops {
		refused(op, 403, 6, "forbidden")
	}

	ld, err := f.q.GetLogicalDatabase(ctx, dbID)
	if err != nil || ld.EnvironmentID != f.envID || ld.InstanceID != f.instID || ld.Username != "bot_owner" || ld.DbName != "bot_data" || ld.Password == "" {
		t.Fatal("wrong logical database")
	}
	app, err := f.q.GetApplication(ctx, appID)
	if err != nil || app.RegistryID == nil || *app.RegistryID != reg.ID || app.SourceType != "image" || app.Image != "registry.example.test/bot" || app.Tag != "v1" || app.Port != 8080 || app.EnvText != "" {
		t.Fatal("wrong image settings or unexpected env literals")
	}
	domains, err := f.q.ListDomainsByApplication(ctx, appID)
	if err != nil || len(domains) != 2 {
		t.Fatal("expected primary and shared host")
	}
	for _, d := range domains {
		if !d.Tls || !d.Exposed || d.IsPrimary && (d.Host != "bot.example.test" || d.Paths != "/start") || !d.IsPrimary && (d.ID != domainID || d.Host != host || d.Paths != "/bot\n/hook") {
			t.Fatal("wrong saved domain settings")
		}
	}
	links, err := f.q.ListDBLinksByApplication(ctx, appID)
	if err != nil || len(links) != 2 {
		t.Fatal("expected exactly two links")
	}
	for _, l := range links {
		switch l.ID {
		case linkID:
			if l.LogicalDatabaseID == nil || *l.LogicalDatabaseID != dbID || l.Scheme != "postgresql" || l.Field != "url" || l.VarName != "DATABASE_URL" {
				t.Fatal("wrong logical database link")
			}
		case linked.ID:
			if l.InstanceID == nil || *l.InstanceID != f.cacheID || l.Field != "password" {
				t.Fatal("wrong server link")
			}
		default:
			t.Fatal("unexpected link")
		}
	}
	if rows, err := f.q.ListDeploymentsByApplication(ctx, appID); err != nil || len(rows) != 0 {
		t.Fatal("provisioning queued a deployment")
	}
}
