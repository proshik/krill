package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/proshik/krill/internal/api"
	"github.com/proshik/krill/internal/backup"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/server"
	"github.com/proshik/krill/internal/testutil"
)

func TestBackupScheduleApplyDoesNotChangeBusyPolicy(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	backupService := backup.New(nil, backup.NewDBStore(db.New(pool)), false)
	e, _, uid := destinationServerWithPool(t, pool, true, false, func(s *server.Server) { s.SetBackups(backupService, nil) })
	org, _, _, source := seedBackupFixture(t, e.q, e.orgSvc, "schedule-busy-owner@example.test")
	if _, err := e.q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: org, UserID: uid, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	token := issueAPIToken(t, e.q, uid, org, api.LevelOperator)
	row, err := e.q.CreateBackup(ctx, db.CreateBackupParams{LogicalDatabaseID: source, DestinationID: destID(t, e.q, org), Retention: 7, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	path := "/backups/schedules/database/" + i64(row.ID)
	result := linkREST(e, token, http.MethodGet, path, "")
	var view api.BackupScheduleView
	if result.Code != http.StatusOK || json.Unmarshal(result.Body.Bytes(), &view) != nil {
		t.Fatalf("inspect returned HTTP %d", result.Code)
	}
	input := fmt.Sprintf(`{"action":"enabled","kind":"database","id":%d,"enabled":false,"expected_revision":%q}`, row.ID, view.Revision)
	result = linkREST(e, token, http.MethodPost, "/backups/schedules/preview", input)
	var preview api.BackupSchedulePreview
	if result.Code != http.StatusOK || json.Unmarshal(result.Body.Bytes(), &preview) != nil {
		t.Fatalf("preview returned HTTP %d", result.Code)
	}
	release, ok := backupService.ReserveSchedule(row.ID)
	if !ok {
		t.Fatal("fixture could not acquire the existing run/restore slot")
	}
	defer release()
	data := fmt.Sprintf(`{"operation_id":%q,"confirmation":%q,"policy_hash":%q}`, preview.OperationID, preview.Confirmation, preview.PolicyHash)
	result = linkREST(e, token, http.MethodPut, path+"/enabled", data)
	if result.Code != http.StatusConflict || !strings.Contains(result.Body.String(), "backup_schedule_busy") {
		t.Fatalf("busy policy returned HTTP %d without busy refusal", result.Code)
	}
	result = linkREST(e, token, http.MethodGet, path, "")
	var stored api.BackupScheduleView
	if result.Code != http.StatusOK || json.Unmarshal(result.Body.Bytes(), &stored) != nil || stored != view {
		t.Fatal("busy refusal changed the policy")
	}
}

func TestBackupScheduleReloadDoesNotConfirmCascadedPolicy(t *testing.T) {
	var e *linkEnv
	var source int64
	e, _, uid := destinationServer(t, true, false, func(s *server.Server) {
		s.SetBackupScheduleReload("database", func(ctx context.Context) error {
			_, err := e.pool.Exec(ctx, `DELETE FROM logical_databases WHERE id=$1`, source)
			return err
		})
	})
	org, _, _, source := seedBackupFixture(t, e.q, e.orgSvc, "schedule-cascade-owner@example.test")
	if _, err := e.q.CreateMember(t.Context(), db.CreateMemberParams{OrganizationID: org, UserID: uid, Role: "admin"}); err != nil {
		t.Fatal(err)
	}
	token := issueAPIToken(t, e.q, uid, org, api.LevelOperator)
	input := fmt.Sprintf(`{"action":"create","kind":"database","source_id":%d,"destination_id":%d,"prefix":"daily","retention":7,"preset":"daily"}`, source, destID(t, e.q, org))
	previewResponse := linkREST(e, token, http.MethodPost, "/backups/schedules/preview", input)
	var preview api.BackupSchedulePreview
	if previewResponse.Code != http.StatusOK || json.Unmarshal(previewResponse.Body.Bytes(), &preview) != nil {
		t.Fatalf("preview returned HTTP %d", previewResponse.Code)
	}
	data := fmt.Sprintf(`{"operation_id":%q,"confirmation":%q,"policy_hash":%q}`, preview.OperationID, preview.Confirmation, preview.PolicyHash)
	res := linkREST(e, token, http.MethodPost, "/backups/schedules", data)
	var out api.BackupScheduleReceipt
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &out) != nil || !out.Changed || out.Scheduler != "pending" {
		t.Fatalf("reload confirmed a cascaded policy: HTTP %d, state %q", res.Code, out.Scheduler)
	}
}

func TestBackupScheduleApplyRechecksMemberAfterSourceWait(t *testing.T) {
	e, _, uid := destinationServer(t, true, false)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	org, _, _, source := seedBackupFixture(t, e.q, e.orgSvc, "schedule-source-owner@example.test")
	destination := destID(t, e.q, org)
	role, err := e.q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: org, UserID: uid, Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	token := issueAPIToken(t, e.q, uid, org, api.LevelOperator)
	input := fmt.Sprintf(`{"action":"create","kind":"database","source_id":%d,"destination_id":%d,"prefix":"verified","retention":7,"cron":"15 4 * * 1"}`, source, destination)
	previewResponse := linkREST(e, token, http.MethodPost, "/backups/schedules/preview", input)
	var preview api.BackupSchedulePreview
	if previewResponse.Code != http.StatusOK || json.Unmarshal(previewResponse.Body.Bytes(), &preview) != nil || preview.Policy.Schedule != "15 4 * * 1" {
		t.Fatalf("admin preview returned HTTP %d", previewResponse.Code)
	}
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `SELECT id FROM logical_databases WHERE id=$1 FOR UPDATE`, source); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		data := fmt.Sprintf(`{"operation_id":%q,"confirmation":%q,"policy_hash":%q}`, preview.OperationID, preview.Confirmation, preview.PolicyHash)
		done <- linkREST(e, token, http.MethodPost, "/backups/schedules", data)
	}()
	awaitDestinationDBWait(t, e.pool, int32(tx.Conn().PgConn().PID()))
	revokeCtx, cancelRevoke := context.WithTimeout(ctx, 2*time.Second)
	defer cancelRevoke()
	if err := e.q.DeleteMember(revokeCtx, role.ID); err != nil {
		t.Fatalf("membership removal blocked behind the source wait: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.Code != http.StatusForbidden || !strings.Contains(res.Body.String(), "backup_schedule_access_denied") {
			t.Fatalf("apply after membership removal: HTTP %d, want 403", res.Code)
		}
	case <-ctx.Done():
		t.Fatal("schedule write did not finish after lock release")
	}
	rows, err := e.q.ListBackupsByLogicalDB(ctx, source)
	if err != nil || len(rows) != 0 {
		t.Fatalf("revoked apply changed policy: %d rows, %v", len(rows), err)
	}
}
