package backup

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/testutil"
)

func TestScheduleRuntimeRejectsStaleGenerationAndReservesAfterCascade(t *testing.T) {
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	const cron = "15 4 * * 1"
	var id, source int64
	err := pool.QueryRow(ctx, `WITH u AS (INSERT INTO users(email,password_hash) VALUES ('schedule@example.test','fixture') RETURNING id),
 o AS (INSERT INTO organizations(name,slug,owner_id) SELECT 'Backup test','backup-test',id FROM u RETURNING id),
 p AS (INSERT INTO projects(name,slug,organization_id) SELECT 'Project','project',id FROM o RETURNING id),
 e AS (INSERT INTO environments(name,slug,project_id) SELECT 'Env','env',id FROM p RETURNING id),
 d AS (INSERT INTO destinations(name,organization_id,bucket,access_key,secret_key) SELECT 'Backup',id,'backup-archive','','' FROM o RETURNING id),
 i AS (INSERT INTO db_instances(organization_id,engine,name,app_name,image,superuser_password) SELECT id,'minio','fixture','krill-minio-s3','fixture','' FROM o RETURNING id),
 b AS (INSERT INTO s3_buckets(instance_id,environment_id,name,access_key,secret_key) SELECT i.id,e.id,'source','','' FROM i,e RETURNING id)
 INSERT INTO bucket_backups(bucket_id,destination_id,schedule,prefix,retention,schedule_generation)
 SELECT b.id,d.id,$1,'legacy',2,3 FROM b,d RETURNING id,bucket_id`, cron).Scan(&id, &source)
	if err != nil {
		t.Fatal(err)
	}
	q := db.New(pool)
	stale := context.WithValue(ctx, scheduledPolicyKey{}, SchedBackup{ID: id, Schedule: cron, Generation: 1})
	if _, release, err := reserveRuntimeScope(stale, q, "bucket", id); !errors.Is(err, ErrStaleSchedule) {
		if release != nil {
			release()
		}
		t.Fatalf("old cron callback for the same expression was admitted: %v", err)
	}
	current := context.WithValue(ctx, scheduledPolicyKey{}, SchedBackup{ID: id, Schedule: cron, Generation: 3})
	scope, release, err := reserveRuntimeScope(current, q, "bucket", id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := pool.Exec(ctx, `DELETE FROM s3_buckets WHERE id=$1`, source); err != nil {
		t.Fatal(err)
	}
	if !HasActiveScheduleOverlap(scope.Scope) {
		t.Fatal("deleting the source released an admitted writer's physical scope")
	}
	release()
	if HasActiveScheduleOverlap(scope.Scope) {
		t.Fatal("scope was not released after the writer finished")
	}
}

func TestScheduleScopeBoundary(t *testing.T) {
	base := Scope{Bucket: "archives", Dir: "tenant/db/"}
	for _, c := range []struct {
		dir  string
		want bool
	}{
		{"tenant/db/", true},
		{"tenant/db/archive/", true},
		{"tenant/", true},
		{"tenant/db-other/", false},
	} {
		other := Scope{Bucket: "archives", Dir: c.dir}
		if got := base.Overlaps(other); got != c.want {
			t.Errorf("%q and %q overlap = %v, want %v", base.Dir, c.dir, got, c.want)
		}
	}
	if base.Overlaps(Scope{Bucket: "another", Dir: base.Dir}) {
		t.Fatal("different bucket names overlapped")
	}
}

func TestScheduleRetentionProtectsForeignObjectVersions(t *testing.T) {
	ctx := t.Context()
	fixture := testutil.NewMinio(t)
	d := Destination{Bucket: fixture.Bucket(t, "scope"), Endpoint: fixture.Endpoint, Region: fixture.Region, AccessKey: fixture.AccessKey, SecretKey: fixture.SecretKey}
	if err := CreateBucket(ctx, d, true); err != nil {
		t.Fatal(err)
	}
	cl, err := clientFor(ctx, d, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: &d.Bucket, VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatal(err)
	}
	scope := RuntimeScope{Scope: Scope{Bucket: d.Bucket, Dir: "owned/db/"}, Owner: "fixture-owner"}
	old := scope.Dir + "2026-01-01T02-00-00Z.sql.gz"
	latest := scope.Dir + "2026-01-01T01-00-00Z.sql.gz"
	foreign := scope.Dir + "2026-01-01T03-00-00Z.sql.gz"
	neighbor := "owned/db-neighbor/2026-01-01T01-00-00Z.sql.gz"
	for _, key := range []string{old, latest} {
		if err := UploadScheduleObject(ctx, d, key, strings.NewReader("archive"), scope.Owner, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := UploadScheduleObject(ctx, d, old, strings.NewReader("must not replace"), scope.Owner, true); err == nil {
		t.Fatal("existing key was overwritten")
	}
	for _, key := range []string{foreign, neighbor} {
		if err := Upload(ctx, d, key, strings.NewReader("foreign"), true); err != nil {
			t.Fatal(err)
		}
	}
	if note := PruneScheduleArchives(ctx, d, scope, ".sql.gz", latest, 1, true); note != "" {
		t.Fatal(note)
	}
	if _, err := Head(ctx, d, old, true); err == nil {
		t.Fatal("older owned copy was not pruned")
	}
	for _, key := range []string{latest, foreign, neighbor} {
		if _, err := Head(ctx, d, key, true); err != nil {
			t.Errorf("protected object missing: %s", key)
		}
	}
	objects, err := OwnedScheduleObjects(ctx, d, scope, func(key string) bool { return strings.HasSuffix(key, ".sql.gz") }, true)
	if err != nil || len(objects) != 1 {
		t.Fatalf("owned version lookup: %v, %d", err, len(objects))
	}
	if err := Upload(ctx, d, latest, strings.NewReader("archive"), true); err != nil {
		t.Fatal(err)
	}
	if err := DeleteOwnedScheduleObject(ctx, d, objects[0], true); err != nil {
		t.Fatal(err)
	}
	if _, err := Head(ctx, d, latest, true); err != nil {
		t.Fatal("version delete removed a same-content replacement")
	}
}

func TestSchedulePrefixIsNotReinterpreted(t *testing.T) {
	for _, prefix := range []string{"/a", "a/", "a//b", "a/../b", "a/%2f/b", "a/.krill-other", "a\\b", "a\x00b"} {
		if ValidSchedulePrefix(prefix) {
			t.Errorf("accepted noncanonical prefix %q", prefix)
		}
	}
	for _, prefix := range []string{"", "tenant/app_1", "daily-archives/v1.2"} {
		if !ValidSchedulePrefix(prefix) {
			t.Errorf("refused canonical prefix %q", prefix)
		}
	}
}
