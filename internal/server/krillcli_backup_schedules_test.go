package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/server"
)

func TestBackupScheduleOperatorGate(t *testing.T) {
	e, org, uid := destinationServer(t, true, false)
	write := issueAPIToken(t, e.q, uid, org, api.LevelWrite)
	operator := issueAPIToken(t, e.q, uid, org, api.LevelOperator)
	const path = "/backups/schedules/database/999"
	for _, tc := range []struct {
		token  string
		status int
		code   string
	}{
		{write, http.StatusForbidden, "forbidden"},
		{operator, http.StatusNotFound, "not_found"},
	} {
		r := linkREST(e, tc.token, http.MethodGet, path, "")
		if r.Code != tc.status || !strings.Contains(r.Body.String(), `"code":"`+tc.code+`"`) {
			t.Errorf("GET schedule returned %d, want %d with %s", r.Code, tc.status, tc.code)
		}
	}
	r := linkREST(e, write, http.MethodPost, "/backups/schedules/preview", `{"ignored": true}`)
	if r.Code != http.StatusForbidden {
		t.Fatalf("non-operator malformed preview returned %d", r.Code)
	}
}

func TestBackupScheduleReadRechecksRevokedPATAfterCatalogWait(t *testing.T) {
	e, org, uid := destinationServer(t, true, false)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	operator := issueAPIToken(t, e.q, uid, org, api.LevelOperator)
	tokens, err := e.q.ListAPITokensByUserAndOrg(ctx, db.ListAPITokensByUserAndOrgParams{UserID: uid, OrgID: org})
	if err != nil || len(tokens) != 1 {
		t.Fatal("missing fixture token")
	}
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `LOCK TABLE destinations IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- linkREST(e, operator, http.MethodGet, "/backups/schedules/database/999", "") }()
	awaitDestinationDBWait(t, e.pool, int32(tx.Conn().PgConn().PID()))
	revokeCtx, cancelRevoke := context.WithTimeout(ctx, 2*time.Second)
	defer cancelRevoke()
	if err := e.q.DeleteAPIToken(revokeCtx, db.DeleteAPITokenParams{ID: tokens[0].ID, UserID: uid}); err != nil {
		t.Fatalf("revocation blocked behind the schedule lookup: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.Code != http.StatusForbidden {
			t.Fatalf("revoked PAT got HTTP %d, want 403 before lookup disclosure", res.Code)
		}
	case <-ctx.Done():
		t.Fatal("schedule lookup did not finish after lock release")
	}
}

func TestBackupScheduleStockParityAndReplay(t *testing.T) {
	e, orgID, uid := destinationServer(t, true, false, func(s *server.Server) {
		s.SetBackupScheduleReload("database", func(context.Context) error { return errors.New("fixture reload refused") })
	})
	ctx := t.Context()
	p, err := e.orgSvc.CreateProject(ctx, orgID, "payments", "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := e.orgSvc.CreateEnvironment(ctx, p.ID, "staging")
	if err != nil {
		t.Fatal(err)
	}
	pg, err := e.q.CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: orgID, Engine: "postgres", Name: "postgres", AppName: "krill-postgres-fixture", Image: "postgres:16", Superuser: "postgres"})
	if err != nil {
		t.Fatal(err)
	}
	logical, err := e.q.CreateLogicalDatabase(ctx, db.CreateLogicalDatabaseParams{InstanceID: pg.ID, EnvironmentID: env.ID, Name: "app", DbName: "app", Username: "app"})
	if err != nil {
		t.Fatal(err)
	}
	app, err := e.q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: env.ID, Name: "web", SourceType: "image", Image: "web", Tag: "1", Domain: "web.example.test", Port: 8080})
	if err != nil {
		t.Fatal(err)
	}
	vol, err := e.q.CreateVolume(ctx, db.CreateVolumeParams{ApplicationID: app.ID, Name: "data", MountPath: "/data"})
	if err != nil {
		t.Fatal(err)
	}
	s3, err := e.q.CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: orgID, Engine: "minio", Name: "silo", AppName: "krill-silo-fixture", Image: "silo:test", Superuser: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	bucket, err := e.q.CreateS3Bucket(ctx, db.CreateS3BucketParams{InstanceID: s3.ID, EnvironmentID: env.ID, Name: "uploads"})
	if err != nil {
		t.Fatal(err)
	}
	dest, err := e.q.CreateDestination(ctx, db.CreateDestinationParams{OrganizationID: orgID, Name: "archive", Endpoint: "https://storage.example.test", Bucket: "archive", Region: "test-region"})
	if err != nil {
		t.Fatal(err)
	}
	operator := issueAPIToken(t, e.q, uid, orgID, api.LevelOperator)
	alias, err := e.q.CreateDestination(ctx, db.CreateDestinationParams{OrganizationID: orgID, Name: "source alias", Endpoint: "https://alias.example.test", Bucket: bucket.Name, Region: "test-region"})
	if err != nil {
		t.Fatal(err)
	}
	selfCopy := fmt.Sprintf(`{"action":"create","kind":"bucket","source_id":%d,"destination_id":%d,"prefix":"snapshots","retention":7,"preset":"daily"}`, bucket.ID, alias.ID)
	if r := linkREST(e, operator, http.MethodPost, "/backups/schedules/preview", selfCopy); r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "backup_schedule_self_copy") {
		t.Fatalf("same-name source alias not refused: HTTP %d", r.Code)
	}
	call := linkMCP(t, e, operator)
	live := httptest.NewServer(e.h)
	defer live.Close()
	cli := buildCLI(t, t.TempDir())
	for _, tc := range []struct {
		kind              string
		source            int64
		preset, scheduler string
	}{
		{"database", logical.ID, "daily", "pending"}, {"volume", vol.ID, "off", "not_required"}, {"bucket", bucket.ID, "off", "not_required"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			input := fmt.Sprintf(`{"action":"create","kind":%q,"source_id":%d,"destination_id":%d,"prefix":"daily","retention":7,"preset":%q}`, tc.kind, tc.source, dest.ID, tc.preset)
			var preview api.BackupSchedulePreview
			r := linkREST(e, operator, http.MethodPost, "/backups/schedules/preview", input)
			if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &preview) != nil || preview.Policy.SourceID != tc.source || preview.Policy.Scope == "" {
				t.Fatalf("preview rejected: %d %s", r.Code, r.Body.String())
			}
			wrongHash := fmt.Sprintf(`{"operation_id":%q,"confirmation":%q,"policy_hash":%q}`, preview.OperationID, preview.Confirmation, strings.Repeat("0", 64))
			if r := linkREST(e, operator, http.MethodPost, "/backups/schedules", wrongHash); r.Code != http.StatusConflict {
				t.Fatalf("mismatched confirmation returned %d, want conflict", r.Code)
			}
			var count int
			if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM backup_schedule_settings WHERE kind=$1 AND source_id=$2`, tc.kind, tc.source).Scan(&count); err != nil || count != 0 {
				t.Fatalf("mismatched confirmation saved a policy: count=%d err=%v", count, err)
			}
			apply := fmt.Sprintf(`{"operation_id":%q,"confirmation":%q,"policy_hash":%q}`, preview.OperationID, preview.Confirmation, preview.PolicyHash)
			var receipt api.BackupScheduleReceipt
			if tc.kind != "database" {
				raw := cli(t, live.URL, operator, r.Body.String(), 0, "backups", "schedules", "create")
				if json.Unmarshal(raw, &receipt) != nil {
					t.Fatal("invalid CLI create receipt")
				}
			}
			r = linkREST(e, operator, http.MethodPost, "/backups/schedules", apply)
			var saved api.BackupScheduleReceipt
			if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &saved) != nil || saved.Policy.ID < 1 || saved.Policy.Scope != preview.Policy.Scope || saved.Scheduler != tc.scheduler {
				t.Fatalf("apply rejected: %d %s", r.Code, r.Body.String())
			}
			if tc.kind != "database" && receipt != saved {
				t.Fatal("CLI and REST create receipts differed")
			}
			receipt = saved
			recovered := cli(t, live.URL, operator, "", 0, "backups", "schedules", "operation", receipt.OperationID)
			if json.Unmarshal(recovered, &saved) != nil || saved != receipt {
				t.Fatal("CLI could not recover the exact receipt")
			}
			text, failed := call("krill_create_backup_schedule", apply)
			var repeat api.BackupScheduleReceipt
			if failed || json.Unmarshal([]byte(text), &repeat) != nil || repeat != receipt {
				t.Fatal("repeat did not return the same saved schedule receipt")
			}
			raw := cli(t, live.URL, operator, "", 0, "backups", "schedules", "show", tc.kind, i64(receipt.Policy.ID))
			var view api.BackupScheduleView
			if json.Unmarshal(raw, &view) != nil || view != receipt.Policy {
				t.Fatal("CLI schedule differed from REST and MCP")
			}
			if r := linkREST(e, operator, http.MethodPost, "/backups/schedules/preview", input); r.Code != http.StatusConflict {
				t.Fatalf("a second preview for a different scope returned %d, want conflict", r.Code)
			}
			deleteInput := fmt.Sprintf(`{"action":"delete","kind":%q,"id":%d,"expected_revision":%q}`, tc.kind, receipt.Policy.ID, receipt.Policy.Revision)
			r = linkREST(e, operator, http.MethodPost, "/backups/schedules/preview", deleteInput)
			var deletion api.BackupSchedulePreview
			if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &deletion) != nil {
				t.Fatalf("delete preview: %d", r.Code)
			}
			deleting := fmt.Sprintf(`{"operation_id":%q,"confirmation":%q,"policy_hash":%q,"confirm_id":%d}`, deletion.OperationID, deletion.Confirmation, deletion.PolicyHash, receipt.Policy.ID)
			deletePath := "/backups/schedules/" + tc.kind + "/" + i64(receipt.Policy.ID) + "/delete"
			removed := linkREST(e, operator, http.MethodPost, deletePath, deleting)
			if removed.Code != http.StatusOK {
				t.Fatalf("delete: %d", removed.Code)
			}
			replayed := linkREST(e, operator, http.MethodPost, deletePath, deleting)
			if replayed.Code != http.StatusOK || replayed.Body.String() != removed.Body.String() {
				t.Fatalf("delete replay did not return the exact original result: HTTP %d", replayed.Code)
			}
			if r := linkREST(e, operator, http.MethodPost, "/backups/schedules", apply); r.Code != http.StatusNotFound {
				t.Fatalf("replay after delete: %d, want 404", r.Code)
			}
		})
	}
	if err := e.q.SetUserAdmin(ctx, db.SetUserAdminParams{ID: uid, IsAdmin: false}); err != nil {
		t.Fatal(err)
	}
	if _, failed := call("krill_get_backup_schedule", `{"kind":"database","id":1}`); !failed {
		t.Fatal("open MCP session retained operator access after demotion")
	}
}
