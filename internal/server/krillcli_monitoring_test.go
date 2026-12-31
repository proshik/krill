package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/metrics"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

func TestKrillCLIMonitoring(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	q := db.New(pool)
	orgs := org.NewService(q)
	cfg := config.Config{AgentAPIEnabled: true, MetricsInterval: 30 * time.Second}
	run := buildCLI(t, t.TempDir())
	const email = "monitor@example.test"
	base, cookie, orgID := nodesOrg(t, q, orgs, email, "Monitoring")
	user, err := q.GetUserByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	member, err := q.GetMembership(ctx, db.GetMembershipParams{OrganizationID: orgID, UserID: user.ID})
	if err != nil {
		t.Fatal(err)
	}
	other, err := orgs.CreateOrg(ctx, mkUser(t, q, "other@example.test"), "Other tenant")
	if err != nil {
		t.Fatal(err)
	}
	app := seedMCPApp(t, q, orgs, orgID)
	if err := q.SetApplicationDomain(ctx, db.SetApplicationDomainParams{ID: app, Domain: "app.example.test"}); err != nil {
		t.Fatal(err)
	}
	foreign := seedMCPApp(t, q, orgs, other.ID)
	_, err = q.CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: other.ID, Engine: "postgres", Name: "private-database", AppName: "krill-private-db", SuperuserPassword: "write-canary"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = q.CreateClusterNode(ctx, db.CreateClusterNodeParams{Name: "worker", SshHost: "worker.example.test", SshKey: "write-canary"})
	if err != nil {
		t.Fatal(err)
	}
	seedCapacity(t, q, "control-plane", 2, 1000)
	seedCapacity(t, q, "worker", 4, 2000)
	for component, value := range map[string]int64{
		"private-panel": 10, "krill-traefik": 15, docker.ServiceName(app): 20,
		docker.ServiceName(foreign): 25, "krill-private-db": 5, "private-container": 7,
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO metric_samples (node, component, ts, cpu_pct, mem_bytes)
			VALUES ('control-plane', $1, now()-interval '15 seconds', $2, $3)`, component, float32(value), value*10); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO metric_samples (node, component, ts, cpu_pct, mem_bytes)
		VALUES ('worker', $1, now()-interval '10 minutes 30 seconds', 17, 900)`, docker.ServiceName(app)); err != nil {
		t.Fatal(err)
	}
	// Compare identical grids across clients but authenticate every request
	// against the live pool, even when the reporting snapshot is unchanged.
	snapshot, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Rollback(ctx)
	s := server.New(cfg, auth.NewService(q), orgs, q, nil, nil, nil, nil)
	s.SetMetrics(metrics.NewDBStore(q))
	s.SetSelfComponentFn(func() string { return "private-panel" })
	svc := api.NewService(q, nil, nil)
	svc.SetEnvTransactions(func(_ context.Context, _ pgx.TxOptions, read func(pgx.Tx) error) error { return read(snapshot) })
	s.SetAPI(api.NewAuthenticator(q, orgs), svc)
	e := &linkEnv{h: s.Router()}
	ts := httptest.NewServer(e.h)
	defer ts.Close()
	operator := issueAPIToken(t, q, user.ID, orgID, api.LevelOperator)
	call := linkMCP(t, e, operator)
	const tool = "krill_monitoring"
	for _, window := range []string{"", "1h", "6h", "24h"} {
		path, args, argv := "/monitoring", `{}`, []string{"monitoring"}
		if window != "" {
			path += "?range=" + window
			args = `{"range":"` + window + `"}`
			argv = append(argv, "--range", window)
		}
		w := linkREST(e, operator, "GET", path, "")
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: HTTP %d, expected uncached report", path, w.Code)
		}
		text, failed := call(tool, args)
		if failed {
			t.Fatalf("%s failed", tool)
		}
		cli := run(t, ts.URL, operator, "", 0, argv...)
		var want map[string]any
		for _, body := range [][]byte{w.Body.Bytes(), []byte(text), cli} {
			var got map[string]any
			if json.Unmarshal(body, &got) != nil || got["scope"] != "cluster" || got["as_of"] == nil || got["fresh_since"] == nil {
				t.Fatal("missing cluster or time scope")
			}
			for _, key := range []string{"private-", "write-canary", "krill-", "Other tenant", "worker.example.test", `"web"`} {
				if bytes.Contains(body, []byte(key)) {
					t.Fatal("monitoring exposed raw component or tenant data")
				}
			}
			if window != "" && (got["range"] != window || got["start"] == nil) {
				t.Fatal("missing history range")
			}
			if want != nil && !reflect.DeepEqual(want, got) {
				t.Fatalf("REST, MCP and CLI disagree for %q", window)
			}
			want = got
		}
		var report api.MonitoringReport
		if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil || len(report.Nodes) != 2 {
			t.Fatal("expected two nodes")
		}
		cp, worker := report.Nodes[0], report.Nodes[1]
		if cp.Current == nil || cp.Current.CPUCorePct != 82 || cp.Current.MemoryBytes != 820 ||
			cp.CPUNodePct == nil || *cp.CPUNodePct != 41 || cp.MemoryTotalBytes == nil || *cp.MemoryTotalBytes != 1000 ||
			!worker.Listed || !worker.Stale || worker.Current != nil || worker.CPUNodePct != nil {
			t.Fatal("wrong fresh or stale totals")
		}
		for group, cpu := range map[string]float64{"control": 10, "infra": 15, "app": 45, "db": 5, "other": 7} {
			g := cp.Groups[group]
			if g == nil || g.Current == nil || g.Current.CPUCorePct != cpu || g.Current.MemoryBytes != cpu*10 {
				t.Errorf("wrong %s aggregate", group)
			}
		}
		if window == "" {
			if len(cp.History) != 0 || len(worker.Groups) != 0 {
				t.Fatal("summary included history")
			}
		} else if h := cp.Groups["app"].History; len(h) == 0 || h[len(h)-1] == nil || h[len(h)-1].CPUCorePct != 45 ||
			worker.Groups["app"] == nil || worker.Groups["app"].Current != nil {
			t.Fatal("wrong group history or stale usage")
		}
	}
	if w := linkREST(e, operator, "GET", "/apps/"+i64(foreign), ""); w.Code != 404 {
		t.Fatal("cluster access must not grant foreign app status")
	}

	mon := getWithCookie(t, e.h, base+"/monitoring/data?range=1h", cookie)
	var data struct {
		Nodes []struct {
			CPU   float64 `json:"cpu_pct"`
			Mem   int     `json:"mem_used"`
			Stale bool
		}
		Series []struct {
			Node string
			CPU  []*float64
		}
	}
	if mon.Code != 200 || json.Unmarshal(mon.Body.Bytes(), &data) != nil || len(data.Nodes) != 2 ||
		data.Nodes[0].CPU != 41 || data.Nodes[0].Mem != 820 || !data.Nodes[1].Stale {
		t.Fatal("panel and API snapshots disagree")
	}
	var total float64
	for _, line := range data.Series {
		if line.Node == "control-plane" {
			if len(line.CPU) != 60 || line.CPU[59] == nil {
				t.Fatal("missing panel bucket for a fresh component")
			}
			total += *line.CPU[59]
		}
	}
	if total != 82 {
		t.Fatal("panel and API bucket totals disagree")
	}
	projects := getWithCookie(t, e.h, base, cookie)
	if projects.Code != 200 || !strings.Contains(projects.Body.String(), "<td>41%</td><td>82%</td>") || !strings.Contains(projects.Body.String(), "<td>—</td><td>—</td>") {
		t.Fatal("Projects and API disagree on percentages or stale node")
	}

	for _, query := range []string{"range=", "range=2h", "range=1h&range=24h", "range=%zz", "org=1"} {
		if w := linkREST(e, operator, "GET", "/monitoring?"+query, ""); w.Code != 400 {
			t.Errorf("%s: %d", query, w.Code)
		}
	}
	for _, args := range []string{`{"range":""}`, `{"range":"2h"}`, `{"range":null}`, `{"range":"1h","range":"24h"}`, `{"org":1}`} {
		if text, failed := call(tool, args); !failed || !strings.HasPrefix(text, "invalid:") {
			t.Errorf("MCP accepted %s", args)
		}
	}
	run(t, ts.URL, operator, "", 2, "monitoring", "--range", "2h")
	run(t, ts.URL, operator, "", 2, "monitoring", "--range=1h", "--range=24h")

	deny := func(token string, invoke func(string, string) (string, bool)) {
		t.Helper()
		if w := linkREST(e, token, "GET", "/monitoring?range=1h", ""); w.Code != 403 {
			t.Fatalf("expected forbidden, got %d", w.Code)
		}
		if text, failed := invoke(tool, `{}`); !failed || !strings.HasPrefix(text, "forbidden:") {
			t.Fatal("MCP retained cluster access")
		}
		run(t, ts.URL, token, "", 6, "monitoring")
	}
	for _, level := range []api.Level{api.LevelRead, api.LevelWrite, api.LevelProvision} {
		token := issueAPIToken(t, q, user.ID, orgID, level)
		deny(token, linkMCP(t, e, token))
	}
	for _, rights := range []struct {
		role  string
		admin bool
	}{{"member", true}, {"owner", false}} {
		if err := q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: member.ID, Role: rights.role}); err != nil {
			t.Fatal(err)
		}
		if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: user.ID, IsAdmin: rights.admin}); err != nil {
			t.Fatal(err)
		}
		assertRoleRevokedPAT(t, e, operator, call)
		operator = issueAPIToken(t, q, user.ID, orgID, api.LevelOperator)
		call = linkMCP(t, e, operator)
		deny(operator, call)
	}
	if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: user.ID, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	for mode, h := range map[string]http.Handler{
		"disabled": server.New(config.Config{}, auth.NewService(q), orgs, q, nil, nil, nil, nil).Router(),
		"fixed":    server.InstalledIngressHTTP(pool, nil, &server.ClientIngressBackends{Config: cfg}, panel.Tokens{}, api.NewService(q, nil, nil)),
		"return":   server.IngressReturnHTTP(pool, cfg, api.NewService(q, nil, nil)),
	} {
		t.Run(mode, func(t *testing.T) {
			if w := linkREST(&linkEnv{h: h}, operator, "GET", "/monitoring", ""); w.Code != 404 {
				t.Fatalf("monitoring: HTTP %d", w.Code)
			}
			restricted := httptest.NewServer(h)
			defer restricted.Close()
			run(t, restricted.URL, operator, "", 2, "monitoring")
			if mode == "disabled" {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, mcpRequest("/mcp", mcpInitializeBody, operator, ""))
				if rec.Code != 404 {
					t.Fatal("disabled MCP mounted")
				}
				return
			}
			if mode == "fixed" {
				text, failed := linkMCP(t, &linkEnv{h: h}, operator)(tool, `{}`)
				if !failed || !strings.HasPrefix(text, "ingress_gateway_locked:") {
					t.Fatal("fixed ingress must lock monitoring")
				}
				return
			}
			sid := mcpInit(t, h, operator)
			closeReq := mcpRequest("/mcp", "", operator, sid)
			closeReq.Method = http.MethodDelete
			defer h.ServeHTTP(httptest.NewRecorder(), closeReq)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, mcpRequest("/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"krill_monitoring","arguments":{}}}`, operator, sid))
			var rpc struct{ Error struct{ Code int } }
			if json.Unmarshal(rec.Body.Bytes(), &rpc) != nil || rpc.Error.Code != -32602 {
				t.Fatal("expected unknown monitoring tool")
			}
		})
	}
}
