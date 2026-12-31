package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/topology"
)

type systemsEngine struct {
	noopEngine
	appService string
}

func (systemsEngine) Nodes(context.Context) ([]docker.SwarmNode, error) {
	return []docker.SwarmNode{{ID: "opaque-input-one", Hostname: "worker.example.test", Role: "manager", Leader: true}}, nil
}

func (e systemsEngine) Tasks(context.Context) ([]docker.TaskInfo, error) {
	return []docker.TaskInfo{{ServiceName: e.appService, NodeID: "opaque-input-one", State: "running"}}, nil
}

func (e systemsEngine) ServiceTaskHistory(_ context.Context, service string, _ int) ([]docker.TaskRecord, error) {
	if service != e.appService {
		return nil, errors.New("unavailable at 192.0.2.44")
	}
	return []docker.TaskRecord{
		{State: "running", Desired: "running", NodeID: "opaque-input-one"},
		{State: "running", Desired: "shutdown", NodeID: "opaque-input-two"},
		{State: "shutdown", Desired: "shutdown", NodeID: "opaque-input-three"},
	}, nil
}

func TestSystemsGraphScope(t *testing.T) {
	engine := &systemsEngine{}
	f, pool := newProvisionServer(t, engine)
	engine.appService = docker.ServiceName(f.appID)
	ctx := t.Context()
	q := f.q
	orgs := org.NewService(q)
	e, err := q.GetEnvironment(ctx, f.envID)
	if err != nil {
		t.Fatal(err)
	}
	far, err := orgs.CreateProject(ctx, f.orgID, "neighbor", "")
	if err != nil {
		t.Fatal(err)
	}
	farEnv, err := orgs.CreateEnvironment(ctx, far.ID, "other")
	if err != nil {
		t.Fatal(err)
	}
	empty, err := orgs.CreateProject(ctx, f.orgID, "unfilled", "")
	if err != nil {
		t.Fatal(err)
	}
	foreignOwner := mkUser(t, q, "graph-foreign@example.test")
	foreign, err := orgs.CreateOrg(ctx, foreignOwner, "foreign")
	if err != nil {
		t.Fatal(err)
	}
	foreignProject, err := orgs.CreateProject(ctx, foreign.ID, "foreign", "")
	if err != nil {
		t.Fatal(err)
	}
	foreignEnv, err := orgs.CreateEnvironment(ctx, foreignProject.ID, "foreign")
	if err != nil {
		t.Fatal(err)
	}
	createDB := func(envID int64, name string) db.LogicalDatabase {
		t.Helper()
		row, err := q.CreateLogicalDatabase(ctx, db.CreateLogicalDatabaseParams{EnvironmentID: envID, InstanceID: f.instID, Name: name, DbName: name, Username: "fixture-role", Password: "fixture-db-secret"})
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	visible := createDB(f.envID, "visible_db")
	createDB(farEnv.ID, "hidden_db")
	bucketServer, err := q.CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: f.orgID, Engine: "minio", Name: "bucket server", AppName: "fixture-s3-server", Image: "minio/minio", Superuser: "fixture-user", SuperuserPassword: "fixture-s3-secret"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := q.CreateS3Bucket(ctx, db.CreateS3BucketParams{InstanceID: bucketServer.ID, EnvironmentID: f.envID, Name: "visible-bucket", AccessKey: "fixture-bucket-access", SecretKey: "fixture-bucket-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = q.CreateBucketLink(ctx, db.CreateBucketLinkParams{ApplicationID: f.appID, BucketID: b.ID, VarName: "BUCKET_CANARY", Field: "bucket"}); err != nil {
		t.Fatal(err)
	}
	if _, err = q.CreateSystem(ctx, db.CreateSystemParams{EnvironmentID: f.envID, Name: "empty-system"}); err != nil {
		t.Fatal(err)
	}
	pg, err := q.GetDBInstance(ctx, f.instID)
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetDBInstanceNode(ctx, db.SetDBInstanceNodeParams{ID: pg.ID, NodeHostname: "private-host.example.test"}); err != nil {
		t.Fatal(err)
	}
	dsn := "postgres://fixture-user:fixture-password@" + pg.AppName + ":5432/"
	writeEnv := func(values string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE applications SET env_text=$1, placement_mode='pin', placement_nodes='opaque-input-one' WHERE id=$2`, values, f.appID); err != nil {
			t.Fatal(err)
		}
	}
	h := &linkEnv{h: f.h}
	get := func(path string) api.SystemsGraph {
		t.Helper()
		var graph api.SystemsGraph
		w := linkREST(h, f.readTok, "GET", path, "")
		decodeInto(t, w, &graph)
		for _, s := range []string{"hidden_db", "fixture-password", "fixture-user", "fixture-db-secret", "postgres://", "DSN_CANARY", "BUCKET_CANARY", "fixture-bucket-", "opaque-input-", "192.0.2.44", pg.AppName} {
			if strings.Contains(w.Body.String(), s) {
				t.Fatalf("graph leaked private or out-of-scope data: %s", s)
			}
		}
		return graph
	}
	writeEnv("DSN_CANARY=" + dsn + "hidden_db?note=/visible_db")
	filtered := get("/topology?project_id=" + i64(e.ProjectID))
	if len(filtered.Projects) != 1 || len(filtered.Environments) != 1 || len(filtered.Databases) != 1 || len(filtered.Servers) != 2 || len(filtered.Buckets) != 1 || len(filtered.Groups) != 1 || len(filtered.Groups[0].AppIDs) != 0 || len(filtered.Links) != 1 || filtered.Links[0].TargetKind != "bucket" {
		t.Fatalf("bad filtered projection: %+v", filtered)
	}
	if p := filtered.Applications[0].Placement; !p.Actual.Known || len(p.Actual.Nodes) != 2 || p.Desired.Mode != "pin" || len(p.Desired.Nodes) != 1 || filtered.Servers[0].Placement.Actual.Known {
		t.Fatalf("bad placement: %+v", p)
	}
	w := linkREST(h, f.readTok, "GET", "/topology?project_id="+i64(e.ProjectID), "")
	if !strings.Contains(w.Body.String(), `"target":"node-`) || strings.Contains(w.Body.String(), "private-host.example.test") {
		t.Fatal("saved server pin must remain opaque and present without Swarm")
	}
	writeEnv("A_HIDDEN=" + dsn + "hidden_db\nZ_VISIBLE=" + dsn + "visible_db")
	schema := get("/environments/" + i64(f.envID) + "/schema")
	if len(schema.Links) != 2 || schema.Links[1].TargetID != visible.ID || !schema.Links[1].Detected {
		t.Fatalf("missing detected edge: %+v", schema.Links)
	}
	writeEnv("DSN_CANARY=" + dsn + "visible_db")
	cookie := loginAs(t, q, "prov-owner@k.local")
	panel := getPage(t, f.h, "/orgs/"+i64(f.orgID)+"/topology/data", cookie, nil)
	var panelGraph topology.Graph
	decodeInto(t, panel, &panelGraph)
	appKey := "app-" + i64(f.appID)
	appMatches, databaseMatches, bucketServerMatches, detectedMatches, bucketEdgeMatches := false, false, false, false, false
	for _, service := range panelGraph.Services {
		if service.ID == appKey && service.Label == schema.Applications[0].Name && service.NodeID == "opaque-input-one" && service.Status == "running" {
			appMatches = schema.Applications[0].Placement.Actual.Known && len(schema.Applications[0].Placement.Actual.Nodes) == 2
		}
		if service.ID == "db-"+i64(schema.Buckets[0].InstanceID) && service.Label == bucketServer.Name && service.Engine == "minio" {
			bucketServerMatches = true
		}
	}
	for _, database := range panelGraph.Dbs {
		if database.ID == schema.Databases[0].ID && database.Name == schema.Databases[0].Name && database.ServiceID == "db-"+i64(schema.Databases[0].InstanceID) {
			databaseMatches = true
		}
	}
	for _, link := range panelGraph.Links {
		if link.From != appKey {
			continue
		}
		if link.ToKind == "logical" && link.ToID == i64(schema.Links[1].TargetID) && link.Detected == schema.Links[1].Detected {
			detectedMatches = true
		}
		if link.ToKind == "instance" && link.ToID == "db-"+i64(schema.Buckets[0].InstanceID) && !link.Detected && schema.Links[0].TargetID == schema.Buckets[0].ID && !schema.Links[0].Detected {
			bucketEdgeMatches = true
		}
	}
	if !appMatches || !databaseMatches || !bucketServerMatches || !detectedMatches || !bucketEdgeMatches {
		t.Fatalf("panel graph comparison: app=%t database=%t bucket-server=%t detected=%t bucket-edge=%t", appMatches, databaseMatches, bucketServerMatches, detectedMatches, bucketEdgeMatches)
	}
	canvas := getPage(t, f.h, fmt.Sprintf("/orgs/%d/projects/%d/environments/%d", f.orgID, e.ProjectID, e.ID), cookie, nil)
	if canvas.Code != 200 || !strings.Contains(canvas.Body.String(), schema.Groups[0].Name) || !strings.Contains(canvas.Body.String(), schema.Buckets[0].Name) {
		t.Fatal("panel canvas did not show the same empty group and bucket")
	}
	if _, err := q.CreateDBLink(ctx, db.CreateDBLinkParams{ApplicationID: f.appID, LogicalDatabaseID: &visible.ID, VarName: "MODELED_CANARY", Field: "url", Scheme: "postgresql"}); err != nil {
		t.Fatal(err)
	}
	if g := get("/environments/" + i64(f.envID) + "/schema"); len(g.Links) != 2 || g.Links[1].Detected {
		t.Fatal("modeled edge did not replace detected duplicate")
	}
	if g := get("/topology?project_id=" + i64(empty.ID)); len(g.Projects) != 1 || g.Applications == nil || len(g.Applications) != 0 || len(g.Servers) != 0 {
		t.Fatal("empty project exposed unrelated inventory")
	}
	var foreignGraph api.SystemsGraph
	foreignTok := issueAPIToken(t, q, foreignOwner, foreign.ID, api.LevelRead)
	decodeInto(t, linkREST(h, foreignTok, "GET", "/topology", ""), &foreignGraph)
	if len(foreignGraph.Projects) != 1 || foreignGraph.Servers == nil || len(foreignGraph.Servers) != 0 {
		t.Fatal("empty tenant exposed server inventory")
	}
	for _, path := range []string{"/topology?project_id=" + i64(foreignProject.ID), "/environments/" + i64(foreignEnv.ID) + "/schema", "/environments/" + i64(foreignEnv.ID) + "/systems"} {
		if w := linkREST(h, f.readTok, "GET", path, ""); w.Code != 404 {
			t.Fatalf("foreign route %s: %d", path, w.Code)
		}
	}
	if w := linkREST(h, f.readTok, "GET", "/environments/proj/prod/databases", ""); w.Code != 200 {
		t.Fatalf("adjacent database route: %d", w.Code)
	}
	op, _ := dbOperator(t, f)
	var snapshot api.EnvironmentSystems
	decodeInto(t, linkREST(h, op, "GET", "/environments/"+i64(f.envID)+"/systems", ""), &snapshot)
	for _, other := range []int64{farEnv.ID, foreignEnv.ID} {
		group, err := q.CreateSystem(ctx, db.CreateSystemParams{EnvironmentID: other, Name: "unrelated"})
		if err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"environment_id":%d,"system_id":%d,"application_id":%d,"expected_revision":%q}`, f.envID, group.ID, f.appID, snapshot.Revision)
		if w := linkREST(h, op, "POST", "/systems/add", body); w.Code != 404 {
			t.Fatalf("out-of-scope grouping write: %d", w.Code)
		}
		if members, err := q.ListSystemMembersByEnvironment(ctx, other); err != nil || len(members) != 0 {
			t.Fatalf("out-of-scope membership changed: %v %v", members, err)
		}
	}
	if len(snapshot.Groups) != 1 {
		t.Fatalf("want one local group, got %d", len(snapshot.Groups))
	}
	group := snapshot.Groups[0].ID
	add := fmt.Sprintf(`{"environment_id":%d,"system_id":%d,"application_id":%d,"expected_revision":%q}`, f.envID, group, f.appID, snapshot.Revision)
	var attached api.SystemChangeResult
	decodeInto(t, linkREST(h, op, "POST", "/systems/add", add), &attached)
	remove := fmt.Sprintf(`{"environment_id":%d,"system_id":%d,"confirm":true,"expected_revision":%q}`, f.envID, group, attached.Revision)
	var deleted api.SystemChangeResult
	decodeInto(t, linkREST(h, op, "POST", "/systems/delete", remove), &deleted)
	if g := get("/environments/" + i64(f.envID) + "/schema"); len(g.Groups) != 0 || len(g.Applications) != 1 || len(g.Buckets) != 1 || len(g.Databases) != 1 || len(g.Servers) != 2 || len(g.Links) != 2 {
		t.Fatal("system delete changed resources outside grouping")
	}
}

func awaitGroupingWaiters(t *testing.T, pool *pgxpool.Pool, query string, count int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var got int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock' AND strpos(query,$1)>0`, query).Scan(&got)
		if err != nil {
			t.Fatalf("checking blocked transactions: %v", err)
		}
		if got >= count {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("expected %d blocked transactions, observed %d", count, got)
		case <-tick.C:
		}
	}
}

func TestSystemsConcurrentPanelAndAPI(t *testing.T) {
	f, pool := newProvisionServer(t, noopEngine{})
	op, m := dbOperator(t, f)
	ctx := t.Context()
	h := &linkEnv{h: f.h}
	q := f.q
	e, err := q.GetEnvironment(ctx, f.envID)
	if err != nil {
		t.Fatal(err)
	}
	a, err := q.CreateSystem(ctx, db.CreateSystemParams{EnvironmentID: f.envID, Name: "first"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := q.CreateSystem(ctx, db.CreateSystemParams{EnvironmentID: f.envID, Name: "second"})
	if err != nil {
		t.Fatal(err)
	}
	path := "/environments/" + i64(f.envID) + "/systems"
	var snapshot api.EnvironmentSystems
	decodeInto(t, linkREST(h, op, "GET", path, ""), &snapshot)
	cookie := loginAs(t, q, "prov-owner@k.local")
	base := fmt.Sprintf("/orgs/%d/projects/%d/environments/%d", f.orgID, e.ProjectID, f.envID)
	add := func(group int64, rev string) string {
		return fmt.Sprintf(`{"environment_id":%d,"application_id":%d,"system_id":%d,"expected_revision":%q}`, f.envID, f.appID, group, rev)
	}
	start := make(chan struct{})
	statuses := make(chan int, 2)
	for _, group := range []int64{a.ID, b.ID} {
		go func() {
			<-start
			statuses <- linkREST(h, op, "POST", "/systems/add", add(group, snapshot.Revision)).Code
		}()
	}
	close(start)
	first, second := <-statuses, <-statuses
	if !((first == 200 && second == 409) || (first == 409 && second == 200)) {
		t.Fatalf("concurrent statuses: %d, %d", first, second)
	}
	if w := postForm(t, f.h, base+"/systems/"+i64(a.ID)+"/apps", cookie, url.Values{"app_id": {i64(f.appID)}}); w.Code != 303 || hasErrFlash(w) {
		t.Fatal("panel add failed")
	}
	decodeInto(t, linkREST(h, op, "GET", path, ""), &snapshot)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := api.LockGrouping(ctx, db.New(tx), f.orgID, e.ProjectID, e.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.New(tx).SetAppSystem(ctx, db.SetAppSystemParams{ApplicationID: f.appID, SystemID: b.ID}); err != nil {
		t.Fatal(err)
	}
	removed := make(chan int, 1)
	go func() {
		removed <- postForm(t, f.h, base+"/systems/"+i64(a.ID)+"/apps/"+i64(f.appID)+"/remove", cookie, url.Values{}).Code
	}()
	apiRemoved := make(chan int, 1)
	go func() {
		apiRemoved <- linkREST(h, op, "POST", "/systems/remove", add(b.ID, snapshot.Revision)).Code
	}()
	awaitGroupingWaiters(t, pool, "LockSystemEnvironment", 2)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if code := <-removed; code != 404 {
		t.Fatalf("stale panel remove: %d", code)
	}
	if code := <-apiRemoved; code != 409 {
		t.Fatalf("stale API remove: %d", code)
	}
	members, err := q.ListSystemMembersByEnvironment(ctx, f.envID)
	if err != nil || len(members) != 1 || members[0].SystemID != b.ID {
		t.Fatalf("new membership was lost: %+v %v", members, err)
	}
	if page := getPage(t, f.h, base, cookie, nil); page.Code != 200 || !strings.Contains(page.Body.String(), `<h2 class="grp-name">second</h2>`) {
		t.Fatal("panel canvas lost the group")
	}
	if page := getPage(t, f.h, "/orgs/"+i64(f.orgID)+"/topology/data", cookie, nil); page.Code != 200 || !json.Valid(page.Body.Bytes()) {
		t.Fatal("panel topology not readable")
	}
	call := linkMCP(t, h, op)
	readToken := issueAPIToken(t, q, m.UserID, f.orgID, api.LevelRead)
	readCall := linkMCP(t, h, readToken)
	for _, role := range []string{"member", "admin"} {
		if err := q.UpdateMemberRole(ctx, db.UpdateMemberRoleParams{ID: m.ID, Role: role}); err != nil {
			t.Fatal(err)
		}
		if err := q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: m.UserID, IsAdmin: role == "member"}); err != nil {
			t.Fatal(err)
		}
		assertRoleRevokedPAT(t, h, op, call)
		op = issueAPIToken(t, q, m.UserID, f.orgID, api.LevelOperator)
		call = linkMCP(t, h, op)
		if text, failed := call("krill_remove_system_app", add(b.ID, snapshot.Revision)); !failed || !strings.HasPrefix(text, "forbidden:") {
			t.Fatal("open MCP session retained mutation rights")
		}
		if _, failed := readCall("krill_list_systems", fmt.Sprintf(`{"environment_id":%d}`, f.envID)); failed {
			t.Fatal("read lost with live membership")
		}
		if _, failed := readCall("krill_topology", `{}`); failed != (role == "member") {
			t.Fatal("topology must follow org role, not global role")
		}
	}
}
