package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/auth"
	"github.com/proshik/krill/internal/config"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/org"
	"github.com/proshik/krill/internal/panel"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

const destinationRESTPath = "/backup-destinations"

func destinationServer(t *testing.T, on, private bool, setup ...func(*server.Server)) (*linkEnv, int64, int64) {
	t.Helper()
	return destinationServerWithPool(t, testutil.NewTestDB(t), on, private, setup...)
}

func destinationServerWithPool(t *testing.T, pool *pgxpool.Pool, on, private bool, setup ...func(*server.Server)) (*linkEnv, int64, int64) {
	t.Helper()
	q := db.New(pool)
	orgs := org.NewService(q)
	uid := mkUser(t, q, "destination-owner@example.com")
	o, err := orgs.CreateOrg(t.Context(), uid, "Destination fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetUserAdmin(t.Context(), db.SetUserAdminParams{ID: uid, IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
	s := server.New(config.Config{AgentAPIEnabled: on, AllowPrivateEgress: private}, auth.NewService(q), orgs, q, nil, nil, nil, nil)
	s.SetDraftTransactions(deploy.PoolConfigTx(pool))
	if on {
		s.SetAPI(api.NewAuthenticator(q, orgs), api.NewService(q, nil, nil))
	}
	for _, configure := range setup {
		configure(s)
	}
	return &linkEnv{h: s.Router(), pool: pool, q: q, orgSvc: orgs}, o.ID, uid
}

func TestKrillCLIDestinationsRejectRepeatedFlagsBeforeHTTP(t *testing.T) {
	var requests atomic.Int32
	revision := strings.Repeat("a", 64)
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":13,"revision":%q}`, revision)
	}))
	defer live.Close()
	run := buildCLI(t, t.TempDir())
	for _, tc := range []struct {
		command, flag, first, second string
	}{
		{"delete", "confirm-id", "13", "13"},
		{"delete", "confirm-id", "12", "13"},
		{"delete", "expected-revision", revision, revision},
		{"delete", "expected-revision", strings.Repeat("b", 64), revision},
		{"create", "name", "primary", "primary"},
		{"create", "name", "other", "primary"},
		{"create", "bucket", "fixture-bucket", "fixture-bucket"},
		{"create", "bucket", "other-bucket", "fixture-bucket"},
		{"create", "region", "us-east-1", "us-east-1"},
		{"create", "region", "us-west-2", "us-east-1"},
		{"create", "endpoint", "", ""},
		{"create", "endpoint", "https://example.com", ""},
	} {
		kind := "different"
		if tc.first == tc.second {
			kind = "identical"
		}
		t.Run(tc.command+"/"+tc.flag+"/"+kind, func(t *testing.T) {
			args := []string{"backups", "destinations", tc.command}
			if tc.command == "delete" {
				args = append(args, "13")
				if tc.flag == "confirm-id" {
					args = append(args, "--expected-revision", revision)
				} else {
					args = append(args, "--confirm-id", "13")
				}
			} else {
				if tc.flag != "name" {
					args = append(args, "--name", "primary")
				}
				if tc.flag != "bucket" {
					args = append(args, "--bucket", "fixture-bucket")
				}
			}
			before := requests.Load()
			defer func() {
				if got := requests.Load() - before; got != 0 {
					t.Errorf("repeated flag sent %d HTTP requests", got)
				}
			}()
			args = append(args, "--"+tc.flag, tc.first, "--"+tc.flag+"="+tc.second)
			run(t, live.URL, "fixture-token", "", 2, args...)
		})
	}
	run(t, live.URL, "fixture-token", "", 0, "backups", "destinations", "delete", "13", "--confirm-id", "13", "--expected-revision", revision)
	if got := requests.Load(); got != 1 {
		t.Fatalf("expected only the non-repeated delete request, got %d requests", got)
	}
}

func TestKrillCLIDestinationsParity(t *testing.T) {
	destinationEncryption(t)
	e, orgID, uid := destinationServer(t, true, false)
	q := e.q
	row, err := q.CreateDestination(t.Context(), db.CreateDestinationParams{OrganizationID: orgID, Name: "primary", Endpoint: "https://example.com/", Region: "us-east-1", Bucket: "fixture-bucket", AccessKey: secret.Enc(destinationAccessMarker), SecretKey: secret.Enc(destinationSecretMarker)})
	if err != nil {
		t.Fatal(err)
	}
	outsider := mkUser(t, q, "outsider@example.com")
	other, _ := e.orgSvc.CreateOrg(t.Context(), outsider, "Outside")
	foreign, err := q.CreateDestination(t.Context(), db.CreateDestinationParams{OrganizationID: other.ID, Name: "foreign"})
	if err != nil {
		t.Fatal(err)
	}
	read := issueAPIToken(t, q, uid, orgID, api.LevelRead)
	operator := issueAPIToken(t, q, uid, orgID, api.LevelOperator)
	rest := linkREST(e, read, http.MethodGet, destinationRESTPath+"/"+i64(row.ID), "")
	var view api.DestinationView
	if rest.Code != 200 || json.Unmarshal(rest.Body.Bytes(), &view) != nil || view.ID != row.ID || view.Revision == "" || !view.Ready {
		t.Fatalf("invalid destination view HTTP %d", rest.Code)
	}
	call := linkMCP(t, e, operator)
	verify := func(text string) {
		t.Helper()
		if strings.Contains(text, destinationAccessMarker) || strings.Contains(text, destinationSecretMarker) || strings.Contains(text, "access_key") || strings.Contains(text, "secret_key") || strings.Contains(text, "enc:v1:") {
			t.Fatal("destination response contained credential data")
		}
	}
	text, failed := call("krill_get_backup_destination", fmt.Sprintf(`{"id":%d}`, row.ID))
	if failed || text != strings.TrimSpace(rest.Body.String()) {
		t.Fatal("REST and MCP metadata differ")
	}
	verify(text)
	live := httptest.NewServer(e.h)
	defer live.Close()
	run := buildCLI(t, t.TempDir())
	raw := run(t, live.URL, read, "", 0, "backups", "destinations", "show", i64(row.ID))
	var cli api.DestinationView
	if json.Unmarshal(raw, &cli) != nil || cli != view {
		t.Fatal("CLI metadata differs")
	}
	verify(string(raw))
	run(t, live.URL, operator, "", 2, "backups", "destinations", "show", "0x1")
	run(t, live.URL, operator, "fixture-input", 3, "backups", "destinations", "create", "--name", "test", "--bucket", "fixture-bucket")
	target := `{"name":"primary","endpoint":"https://example.com","region":"us-east-1","bucket":"fixture-bucket"}`
	for _, level := range []api.Level{api.LevelRead, api.LevelWrite, api.LevelProvision} {
		tok := issueAPIToken(t, q, uid, orgID, level)
		if n := linkREST(e, tok, http.MethodPost, destinationRESTPath+"/preview", `not-json`).Code; n != 403 {
			t.Fatalf("legacy %s preview = %d", level, n)
		}
		if n := linkREST(e, tok, http.MethodPost, destinationRESTPath+"/"+i64(foreign.ID)+"/delete", `not-json`).Code; n != 403 {
			t.Fatalf("legacy %s delete = %d", level, n)
		}
	}
	if n := linkREST(e, operator, http.MethodGet, destinationRESTPath+"/"+i64(foreign.ID), "").Code; n != 404 {
		t.Fatalf("foreign endpoint = %d", n)
	}
	if n := linkREST(e, operator, http.MethodPost, destinationRESTPath+"/preview", strings.Replace(target, `"name":"primary"`, `"name":"primary","name":"primary"`, 1)).Code; n != 400 {
		t.Fatalf("duplicate name = %d", n)
	}
	if n := linkREST(e, operator, http.MethodPost, destinationRESTPath, `not-json`).Code; n != 409 {
		t.Fatalf("insecure apply = %d", n)
	}
	plain := httptest.NewRequest(http.MethodPost, "http://example.com/api/v1"+destinationRESTPath, strings.NewReader(`{}`))
	plain.Header.Set("Authorization", "Bearer "+operator)
	plain.Header.Set("X-Forwarded-Proto", "https")
	plain.Header.Set("Content-Type", "application/json")
	blocked := httptest.NewRecorder()
	e.h.ServeHTTP(blocked, plain)
	if blocked.Code != 409 || !strings.Contains(blocked.Body.String(), "protected_input_required") {
		t.Fatal("untrusted forwarding header enabled protected input")
	}
	if text, failed := call("krill_preview_backup_destination", target); failed {
		t.Fatalf("MCP preview refused safe target: %s", text)
	}
	if text, failed := call("krill_preview_backup_destination", strings.TrimSuffix(target, "}")+`,"secret_key":"`+destinationSecretMarker+`"}`); !failed || strings.Contains(text, destinationSecretMarker) {
		t.Fatal("MCP preview accepted or echoed a credential field")
	}
	preview := linkREST(e, operator, http.MethodPost, destinationRESTPath+"/preview", target)
	var p api.DestinationPreview
	if preview.Code != 200 || json.Unmarshal(preview.Body.Bytes(), &p) != nil || p.Confirmation == "" {
		t.Fatalf("preview HTTP %d", preview.Code)
	}
	tlsREST := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://example.com/api/v1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+operator)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		return rec
	}
	in := func(secret string) string {
		payload, err := json.Marshal(api.DestinationApply{DestinationTarget: p.DestinationTarget, Confirmation: p.Confirmation, DestinationCredentials: api.DestinationCredentials{AccessKey: destinationAccessMarker, SecretKey: secret}})
		if err != nil {
			t.Fatal("could not encode fixture request")
		}
		return string(payload)
	}
	for range 2 {
		applied := tlsREST(destinationRESTPath, in(destinationSecretMarker))
		var out api.DestinationCreated
		if applied.Code != 200 || json.Unmarshal(applied.Body.Bytes(), &out) != nil || out.ID != row.ID || out.Created {
			t.Fatalf("exact repeat HTTP %d", applied.Code)
		}
		verify(applied.Body.String())
	}
	if n := tlsREST(destinationRESTPath, in("other-fixture-secret")).Code; n != 409 {
		t.Fatalf("changed pair = %d", n)
	}
	deletion := fmt.Sprintf(`{"id":%d,"confirm_id":%d,"expected_revision":%q}`, row.ID, row.ID, view.Revision)
	member, err := q.GetMembership(t.Context(), db.GetMembershipParams{OrganizationID: orgID, UserID: uid})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: member.ID, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	assertRoleRevokedPAT(t, e, operator, call)
	operator = issueAPIToken(t, q, uid, orgID, api.LevelOperator)
	call = linkMCP(t, e, operator)
	if n := tlsREST(destinationRESTPath, in(destinationSecretMarker)).Code; n != 403 {
		t.Fatalf("non-owner protected input = %d", n)
	}
	if err := q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: member.ID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	if msg, failed := call("krill_delete_backup_destination", deletion); !failed || !strings.HasPrefix(msg, "unauthorized:") {
		t.Fatal("open MCP session retained delete capability")
	}
	if err := q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: member.ID, Role: "owner"}); err != nil {
		t.Fatal(err)
	}
	assertRoleRevokedPAT(t, e, operator, call)
	operator = issueAPIToken(t, q, uid, orgID, api.LevelOperator)
	run(t, live.URL, operator, "", 0, "backups", "destinations", "delete", i64(row.ID), "--expected-revision", view.Revision, "--confirm-id", i64(row.ID))
	if n := tlsREST(destinationRESTPath, in(destinationSecretMarker)).Code; n != 409 {
		t.Fatalf("used preview recreated removed target: %d", n)
	}
	if rows, err := q.ListDestinationsByOrg(t.Context(), orgID); err != nil || len(rows) != 0 {
		t.Fatalf("destination remains after removal, or lookup failed: %d %v", len(rows), err)
	}
}

func TestKrillCLIDestinationsListEscapesLegacyName(t *testing.T) {
	e, orgID, uid := destinationServer(t, true, false)
	for _, name := range []string{"legacy\tstorage", "regular"} {
		if _, err := e.q.CreateDestination(t.Context(), db.CreateDestinationParams{OrganizationID: orgID, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	token := issueAPIToken(t, e.q, uid, orgID, api.LevelRead)
	live := httptest.NewServer(e.h)
	defer live.Close()
	run := buildCLI(t, t.TempDir())
	out := run(t, live.URL, token, "", 0, "backups", "destinations", "list")
	var rows []api.DestinationView
	if err := json.Unmarshal(out, &rows); err != nil || len(rows) != 2 || rows[0].Name != `"legacy\tstorage"` || rows[1].Name != "regular" {
		t.Fatal("legacy name made the list unusable or was not displayed safely")
	}
}

func TestDestinationCorruptParentChainIsHiddenAndNotDeleted(t *testing.T) {
	destinationEncryption(t)
	e, orgID, uid := destinationServer(t, true, false)
	ctx, q := t.Context(), e.q
	target := api.DestinationTarget{Name: "fixture-storage", Endpoint: "https://127.0.0.1:1", Region: "us-east-1", Bucket: "fixture-bucket"}
	pair := api.DestinationCredentials{AccessKey: destinationAccessMarker, SecretKey: destinationSecretMarker}
	row, err := q.CreateDestination(ctx, db.CreateDestinationParams{OrganizationID: orgID, Name: target.Name, Endpoint: target.Endpoint, Region: target.Region, Bucket: target.Bucket, AccessKey: secret.Enc(pair.AccessKey), SecretKey: secret.Enc(pair.SecretKey)})
	if err != nil {
		t.Fatal(err)
	}
	operator := issueAPIToken(t, q, uid, orgID, api.LevelOperator)
	encode := func(v any) string {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal("could not encode fixture input")
		}
		return string(b)
	}
	item := destinationRESTPath + "/" + i64(row.ID)
	initial := linkREST(e, operator, http.MethodGet, item, "")
	var view api.DestinationView
	if initial.Code != http.StatusOK || json.Unmarshal(initial.Body.Bytes(), &view) != nil || view.Revision == "" {
		t.Fatal("seed destination was not visible before adding the corrupt reference")
	}
	initial = linkREST(e, operator, http.MethodPost, destinationRESTPath+"/preview", encode(target))
	var preview api.DestinationPreview
	if initial.Code != http.StatusOK || json.Unmarshal(initial.Body.Bytes(), &preview) != nil || preview.Confirmation == "" {
		t.Fatal("seed destination could not be previewed before adding the corrupt reference")
	}
	outside, err := e.orgSvc.CreateOrg(ctx, mkUser(t, q, "destination-other@example.com"), "Outside")
	if err != nil {
		t.Fatal(err)
	}
	project, err := e.orgSvc.CreateProject(ctx, outside.ID, "Foreign project", "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := e.orgSvc.CreateEnvironment(ctx, project.ID, "foreign-environment")
	if err != nil {
		t.Fatal(err)
	}
	instance, err := q.CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: orgID, Name: "pg", Engine: "postgres", AppName: "fixture-chain-pg", Image: "postgres:16", Superuser: "postgres"})
	if err != nil {
		t.Fatal(err)
	}
	database, err := q.CreateLogicalDatabase(ctx, db.CreateLogicalDatabaseParams{InstanceID: instance.ID, EnvironmentID: env.ID, Name: "db", DbName: "db", Username: "db"})
	if err != nil {
		t.Fatal(err)
	}
	schedule, err := q.CreateBackup(ctx, db.CreateBackupParams{LogicalDatabaseID: database.ID, DestinationID: row.ID, Retention: 1, Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	assertHidden := func(label string, rec *httptest.ResponseRecorder, status int) {
		t.Helper()
		body := rec.Body.String()
		assertDestinationNoSecrets(t, body)
		if rec.Code != status || strings.Contains(body, target.Name) || strings.Contains(body, target.Endpoint) || strings.Contains(body, "confirmation") {
			t.Errorf("%s: expected no destination data and HTTP %d, got %d", label, status, rec.Code)
		}
	}
	list := linkREST(e, operator, http.MethodGet, destinationRESTPath, "")
	assertHidden("list", list, http.StatusOK)
	if strings.TrimSpace(list.Body.String()) != "[]" {
		t.Error("list included a row with a broken parent chain")
	}
	assertHidden("get", linkREST(e, operator, http.MethodGet, item, ""), http.StatusNotFound)
	in := api.DestinationDelete{ConfirmID: row.ID, ExpectedRevision: view.Revision}
	assertHidden("delete", linkREST(e, operator, http.MethodPost, item+"/delete", encode(in)), http.StatusNotFound)
	in.ExpectedRevision = strings.Repeat("0", 64)
	assertHidden("delete with a stale revision", linkREST(e, operator, http.MethodPost, item+"/delete", encode(in)), http.StatusNotFound)
	assertHidden("preview", linkREST(e, operator, http.MethodPost, destinationRESTPath+"/preview", encode(target)), http.StatusNotFound)
	apply := api.DestinationApply{DestinationTarget: target, Confirmation: preview.Confirmation, DestinationCredentials: pair}
	req := httptest.NewRequest(http.MethodPost, "https://example.com/api/v1"+destinationRESTPath, strings.NewReader(encode(apply)))
	req.Header.Set("Authorization", "Bearer "+operator)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	assertHidden("apply of the earlier preview", rec, http.StatusNotFound)
	if stored, err := q.GetDestination(ctx, row.ID); err != nil || stored != row {
		t.Error("the original destination was removed or changed")
	}
	if stored, err := q.GetBackup(ctx, schedule.ID); err != nil || stored.DestinationID != row.ID || stored.Enabled {
		t.Error("the disabled schedule was removed or changed")
	}
}

func TestDestinationPanelStockFenceWithAPIOff(t *testing.T) {
	destinationEncryption(t)
	var blocked, held atomic.Bool
	var heads, released atomic.Int32
	var committed func() bool
	blocked.Store(true)
	fixture, orgID, uid := destinationServer(t, false, true, func(s *server.Server) {
		stock := api.NewService(nil, nil, nil)
		stock.SetDomainWriteLock(func(context.Context) (func(), error) {
			if blocked.Load() {
				return nil, errors.New("fixture gateway busy")
			}
			if !held.CompareAndSwap(false, true) {
				t.Error("stock write lock taken twice")
			}
			return func() {
				if !committed() {
					t.Error("stock write lock released before destination commit")
				}
				held.Store(false)
				released.Add(1)
			}, nil
		})
		s.SetStockWriteLock(stock.LockResourceWrite)
	})
	committed = func() bool {
		rows, err := fixture.q.ListDestinationsByOrg(t.Context(), orgID)
		return err == nil && len(rows) == 1 && rows[0].Name == "primary"
	}
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		heads.Add(1)
		if r.Method != http.MethodHead || !held.Load() || committed() {
			t.Error("expected HeadBucket while the fence is held and before the row is saved")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer s3.Close()
	cookie := loginAs(t, fixture.q, "destination-owner@example.com")
	path := "/orgs/" + i64(orgID) + "/destinations"
	if rec := linkREST(fixture, issueAPIToken(t, fixture.q, uid, orgID, api.LevelRead), http.MethodGet, destinationRESTPath, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("Agent API is not off: %d", rec.Code)
	}
	rec := postForm(t, fixture.h, path, cookie, destinationFormData(s3.URL))
	rows, err := fixture.q.ListDestinationsByOrg(t.Context(), orgID)
	if rec.Code != http.StatusLocked || heads.Load() != 0 || len(rows) != 0 || err != nil {
		t.Fatalf("locked panel write: status=%d HEAD=%d rows=%d err=%v", rec.Code, heads.Load(), len(rows), err)
	}
	blocked.Store(false)
	rec = postForm(t, fixture.h, path, cookie, destinationFormData(s3.URL))
	if rec.Code != http.StatusSeeOther || hasErrFlash(rec) || heads.Load() != 1 || held.Load() || released.Load() != 1 || !committed() {
		t.Fatalf("allowed panel write: status=%d HEAD=%d held=%t released=%d", rec.Code, heads.Load(), held.Load(), released.Load())
	}
}

func TestDestinationRevokedDuringProbe(t *testing.T) {
	destinationEncryption(t)
	e, orgID, uid := destinationServer(t, true, true)
	cookie := loginAs(t, e.q, "destination-owner@example.com")
	started, finish := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-finish:
			w.WriteHeader(200)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer func() {
		select {
		case <-finish:
		default:
			close(finish)
		}
	}()
	path := "/orgs/" + i64(orgID) + "/destinations"
	form := destinationFormData(srv.URL)
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- postForm(t, e.h, path, cookie, form) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("HEAD did not start")
	}
	m, err := e.q.GetMembership(t.Context(), db.GetMembershipParams{OrganizationID: orgID, UserID: uid})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: m.ID, Role: "member"}); err != nil {
		t.Fatal(err)
	}
	close(finish)
	if rec := <-result; rec.Code != 403 {
		t.Fatalf("revoked panel write: %d", rec.Code)
	}
	if rows, err := e.q.ListDestinationsByOrg(t.Context(), orgID); err != nil || len(rows) != 0 {
		t.Fatalf("revoked write persisted: rows=%d err=%v", len(rows), err)
	}
	if err := e.q.UpdateMemberRole(t.Context(), db.UpdateMemberRoleParams{ID: m.ID, Role: "owner"}); err != nil {
		t.Fatal(err)
	}
	csrf := httptest.NewRequest(http.MethodPost, path, strings.NewReader(url.Values{"name": {"denied"}}.Encode()))
	csrf.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	csrf.Header.Set("Origin", "https://other.example.com")
	csrf.AddCookie(cookie)
	rejected := httptest.NewRecorder()
	e.h.ServeHTTP(rejected, csrf)
	if rejected.Code != 403 || !strings.Contains(rejected.Body.String(), "cross-origin request blocked") {
		t.Fatal("panel did not reject the cross-origin form")
	}
}

func TestBackupDestinationIngressNoWidening(t *testing.T) {
	e, orgID, uid := destinationServer(t, true, false)
	token := issueAPIToken(t, e.q, uid, orgID, api.LevelOperator)
	fixed := &linkEnv{h: server.InstalledIngressHTTP(e.pool, nil, &server.ClientIngressBackends{}, panel.Tokens{}, api.NewService(e.q, nil, nil))}
	if n := linkREST(fixed, token, http.MethodGet, destinationRESTPath, "").Code; n != 404 {
		t.Fatalf("fixed list = %d", n)
	}
	if n := linkREST(fixed, token, http.MethodPost, destinationRESTPath+"/preview", `{}`).Code; n != 423 {
		t.Fatalf("fixed preview = %d", n)
	}
	call := linkMCP(t, fixed, token)
	if msg, failed := call("krill_preview_backup_destination", `{}`); !failed || !strings.HasPrefix(msg, "ingress_gateway_locked:") {
		t.Fatalf("unexpected fixed response: %q", msg)
	}
}
