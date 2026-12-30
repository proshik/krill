package server_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proshik/krill/internal/api"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/server"
)

func awaitDestinationDBWait(t *testing.T, pool *pgxpool.Pool, blockingPID int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var found bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`, blockingPID).Scan(&found)
		if err != nil {
			t.Fatal(err)
		}
		if found {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("database did not witness a competing transaction waiting")
		case <-tick.C:
		}
	}
}

func TestDestinationReadsRecheckGrantAfterCatalogWait(t *testing.T) {
	e, orgID, _ := destinationServer(t, true, false, func(s *server.Server) { s.SetDraftTransactions(nil) })
	const name = "read-grant-fixture"
	row, err := e.q.CreateDestination(t.Context(), db.CreateDestinationParams{OrganizationID: orgID, Name: name})
	if err != nil {
		t.Fatal(err)
	}
	for surface, path := range map[string]string{"list": destinationRESTPath, "get": destinationRESTPath + "/" + i64(row.ID)} {
		for _, revoke := range []string{"token", "member"} {
			t.Run(surface+"/"+revoke, func(t *testing.T) {
				ctx := t.Context()
				uid := mkUser(t, e.q, surface+"-"+revoke+"@example.com")
				member, err := e.q.CreateMember(ctx, db.CreateMemberParams{OrganizationID: orgID, UserID: uid, Role: "member"})
				if err != nil {
					t.Fatal(err)
				}
				token := issueAPIToken(t, e.q, uid, orgID, api.LevelRead)
				if res := linkREST(e, token, http.MethodGet, path, ""); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), name) {
					t.Fatalf("live read/member did not see the destination: HTTP %d", res.Code)
				}
				tokens, err := e.q.ListAPITokensByUserAndOrg(ctx, db.ListAPITokensByUserAndOrgParams{UserID: uid, OrgID: orgID})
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
				go func() { done <- linkREST(e, token, http.MethodGet, path, "") }()
				awaitDestinationDBWait(t, e.pool, int32(tx.Conn().PgConn().PID()))
				if revoke == "token" {
					err = e.q.DeleteAPIToken(ctx, db.DeleteAPITokenParams{ID: tokens[0].ID, UserID: uid})
				} else {
					err = e.q.DeleteMember(ctx, member.ID)
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				select {
				case res := <-done:
					body := res.Body.String()
					if res.Code != http.StatusForbidden || !strings.Contains(body, "destination_access_denied") || strings.Contains(body, name) {
						t.Fatalf("read after %s revocation: HTTP %d, returned destination: %t", revoke, res.Code, strings.Contains(body, name))
					}
				case <-time.After(5 * time.Second):
					t.Fatal("request did not finish after releasing the catalog")
				}
			})
		}
	}
}

func TestDestinationDeleteConcurrentReference(t *testing.T) {
	e, orgID, _ := destinationServer(t, false, false)
	ctx := t.Context()
	q := e.q
	p, err := e.orgSvc.CreateProject(ctx, orgID, "P", "")
	if err != nil {
		t.Fatal(err)
	}
	env, err := e.orgSvc.CreateEnvironment(ctx, p.ID, "test")
	if err != nil {
		t.Fatal(err)
	}
	pg, err := q.CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: orgID, Name: "pg", Engine: "postgres", AppName: "fixture-pg", Image: "postgres:16", Superuser: "postgres"})
	if err != nil {
		t.Fatal(err)
	}
	ldb, err := q.CreateLogicalDatabase(ctx, db.CreateLogicalDatabaseParams{InstanceID: pg.ID, EnvironmentID: env.ID, Name: "db", DbName: "db", Username: "db"})
	if err != nil {
		t.Fatal(err)
	}
	mi, err := q.CreateDBInstance(ctx, db.CreateDBInstanceParams{OrganizationID: orgID, Name: "s3", Engine: "minio", AppName: "fixture-s3", Image: "silo", Superuser: "root"})
	if err != nil {
		t.Fatal(err)
	}
	bucket, err := q.CreateS3Bucket(ctx, db.CreateS3BucketParams{InstanceID: mi.ID, EnvironmentID: env.ID, Name: "fixture-bucket"})
	if err != nil {
		t.Fatal(err)
	}
	app, err := q.CreateApplication(ctx, db.CreateApplicationParams{EnvironmentID: env.ID, Name: "app", Image: "alpine", Tag: "latest", Domain: "example.com", Port: 80, SourceType: "image"})
	if err != nil {
		t.Fatal(err)
	}
	vol, err := q.CreateVolume(ctx, db.CreateVolumeParams{ApplicationID: app.ID, Name: "fixture", MountPath: "/data"})
	if err != nil {
		t.Fatal(err)
	}
	svc := api.NewDestinations(q, deploy.PoolConfigTx(e.pool), func(context.Context) (func(), error) { return func() {}, nil }, false)
	for _, tc := range []struct {
		name   string
		insert func(context.Context, pgx.Tx, int64) error
	}{
		{"database", func(ctx context.Context, tx pgx.Tx, id int64) error {
			_, err := db.New(tx).CreateBackup(ctx, db.CreateBackupParams{LogicalDatabaseID: ldb.ID, DestinationID: id, Retention: 1, Enabled: false})
			return err
		}},
		{"volume", func(ctx context.Context, tx pgx.Tx, id int64) error {
			_, err := db.New(tx).CreateVolumeBackup(ctx, db.CreateVolumeBackupParams{AppVolumeID: vol.ID, DestinationID: id, Retention: 1, Enabled: false})
			return err
		}},
		{"bucket", func(ctx context.Context, tx pgx.Tx, id int64) error {
			b, err := db.New(tx).CreateBucketBackup(ctx, db.CreateBucketBackupParams{BucketID: bucket.ID, DestinationID: id, Retention: 1})
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE bucket_backups SET enabled=false WHERE id=$1`, b.ID)
			return err
		}},
	} {
		seed := func(t *testing.T) (int64, api.DestinationDelete) {
			t.Helper()
			r, err := q.CreateDestination(t.Context(), db.CreateDestinationParams{OrganizationID: orgID, Name: t.Name()})
			if err != nil {
				t.Fatal(err)
			}
			rows, err := svc.Views(t.Context(), orgID, r.ID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("read dest: %v", err)
			}
			return r.ID, api.DestinationDelete{ConfirmID: r.ID, ExpectedRevision: rows[0].Revision}
		}
		t.Run(tc.name+"-insert-first", func(t *testing.T) {
			ctx := t.Context()
			id, in := seed(t)
			tx, err := e.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			if err := tc.insert(ctx, tx, id); err != nil {
				t.Fatal(err)
			}
			pid := int32(tx.Conn().PgConn().PID())
			result := make(chan error, 1)
			go func() {
				_, err := svc.Delete(ctx, orgID, id, in, func(context.Context, pgx.Tx) error { return nil })
				result <- err
			}()
			awaitDestinationDBWait(t, e.pool, pid)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			var conflict *api.Error
			if err := <-result; !errors.As(err, &conflict) || conflict.Message != "destination_in_use" {
				t.Fatalf("delete did not refuse the committed disabled schedule: %v", err)
			}
		})
		t.Run(tc.name+"-delete-first", func(t *testing.T) {
			ctx := t.Context()
			id, in := seed(t)
			locked := make(chan int32, 1)
			release := make(chan struct{})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			removed := make(chan error, 1)
			var checks int
			go func() {
				_, err := svc.Delete(ctx, orgID, id, in, func(ctx context.Context, tx pgx.Tx) error {
					checks++
					if checks == 2 {
						locked <- int32(tx.Conn().PgConn().PID())
						select {
						case <-release:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return nil
				})
				removed <- err
			}()
			var pid int32
			select {
			case pid = <-locked:
			case err := <-removed:
				t.Fatalf("could not lock destination: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("delete did not reach row lock")
			}
			writer := make(chan error, 1)
			go func() { writer <- pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error { return tc.insert(ctx, tx, id) }) }()
			awaitDestinationDBWait(t, e.pool, pid)
			close(release)
			if err := <-removed; err != nil {
				t.Fatal(err)
			}
			var pg *pgconn.PgError
			if err := <-writer; !errors.As(err, &pg) || pg.Code != "23503" {
				t.Fatal(fmt.Errorf("expected foreign-key refusal from competing writer: %w", err))
			}
		})
	}
}
