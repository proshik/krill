package volume

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/proshik/krill/internal/backup"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/oplock"
	"github.com/proshik/krill/internal/testutil"
)

// mockVolEngine is a configurable VolEngine that records its call sequence.
type mockVolEngine struct {
	mu    sync.Mutex
	calls []string

	// archiveFn writes the archive payload to out (defaults to a fixed payload).
	archiveFn func(out io.Writer) error
	// restoreFn consumes the restore stream (defaults to draining into restored).
	restoreFn func(in io.Reader) error
	restored  []byte

	// scaleErr lets the test fail the first N ServiceScale(replicas>0) calls.
	scaleUpFailFirst int
	scaleErr         error

	// state is returned by ServiceState; defaults to Running:0.
	state docker.ServiceState

	// restoreLockHeld records, per ServiceScale call, whether the app's
	// restore marker (oplock.AppRestore(lockApp)) was set and its lock free;
	// lockApp 0 = off.
	lockApp         int64
	restoreLockHeld []bool
}

func (m *mockVolEngine) record(s string) {
	m.mu.Lock()
	m.calls = append(m.calls, s)
	m.mu.Unlock()
}

func (m *mockVolEngine) callSeq() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.calls))
	copy(out, m.calls)
	return out
}

func (m *mockVolEngine) VolumeArchive(_ context.Context, _ string, out io.Writer, _ string) error {
	m.record("archive")
	if m.archiveFn != nil {
		return m.archiveFn(out)
	}
	_, err := out.Write([]byte("PAYLOAD-123"))
	return err
}

func (m *mockVolEngine) VolumeRestore(_ context.Context, _ string, in io.Reader, _ string) error {
	m.record("restore")
	if m.restoreFn != nil {
		return m.restoreFn(in)
	}
	b, err := io.ReadAll(in)
	m.mu.Lock()
	m.restored = b
	m.mu.Unlock()
	return err
}

func (m *mockVolEngine) ServiceScale(_ context.Context, name string, replicas uint64) error {
	m.mu.Lock()
	if m.lockApp != 0 {
		name := oplock.AppRestore(m.lockApp)
		m.restoreLockHeld = append(m.restoreLockHeld, oplock.Marked(name) && !oplock.Held(name))
	}
	if replicas == 0 {
		m.calls = append(m.calls, "scale0")
	} else {
		m.calls = append(m.calls, "scaleUp")
		if m.scaleUpFailFirst > 0 {
			m.scaleUpFailFirst--
			m.mu.Unlock()
			if m.scaleErr != nil {
				return m.scaleErr
			}
			return errors.New("scale up failed")
		}
	}
	m.mu.Unlock()
	return nil
}

func (m *mockVolEngine) ServiceState(_ context.Context, _ string) (docker.ServiceState, error) {
	m.record("state")
	return m.state, nil
}

// mockVolStore is an in-memory VolumeStore for service tests.
type mockVolStore struct {
	backups map[int64]VolBackupRow
	target  VolTarget
	dst     backup.Destination

	mu      sync.Mutex
	results []string // status values recorded via SetVolumeBackupResult
}

func (s *mockVolStore) GetVolumeBackup(_ context.Context, id int64) (VolBackupRow, error) {
	b, ok := s.backups[id]
	if !ok {
		return VolBackupRow{}, errors.New("no such backup")
	}
	return b, nil
}

func (s *mockVolStore) GetVolTarget(_ context.Context, _ int64) (VolTarget, error) {
	return s.target, nil
}

func (s *mockVolStore) GetDestination(_ context.Context, _ int64) (backup.Destination, error) {
	return s.dst, nil
}

func (s *mockVolStore) SetVolumeBackupResult(_ context.Context, _ int64, _ time.Time, status, _ string) error {
	s.mu.Lock()
	s.results = append(s.results, status)
	s.mu.Unlock()
	return nil
}

func (s *mockVolStore) ListEnabledBackups(_ context.Context) ([]backup.SchedBackup, error) {
	out := make([]backup.SchedBackup, 0, len(s.backups))
	for id := range s.backups {
		out = append(out, backup.SchedBackup{ID: id})
	}
	return out, nil
}

// newMinioStore creates a bucket on the shared S3 server and returns a store
// wired to a single backup id with the given prefix/retention.
func newMinioStore(t *testing.T, prefix string, retention int) (*mockVolStore, backup.Destination) {
	t.Helper()
	m := testutil.NewMinio(t)
	dst := backup.Destination{Endpoint: m.Endpoint, Bucket: m.Bucket(t, "test"), Region: m.Region, AccessKey: m.AccessKey, SecretKey: m.SecretKey}
	if err := backup.CreateBucket(context.Background(), dst, true); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	store := &mockVolStore{
		backups: map[int64]VolBackupRow{
			1: {ID: 1, AppVolumeID: 10, DestinationID: 100, Prefix: prefix, Retention: retention},
		},
		target: VolTarget{AppVolumeID: 10, AppID: 42, VolumeName: "data", ServiceName: docker.ServiceName(42), Replicas: 2},
		dst:    dst,
	}
	return store, dst
}

type sizeNotifier struct {
	sizes map[int64]int64
}

func (n *sizeNotifier) VolumeBackupFailed(context.Context, int64, string)  {}
func (n *sizeNotifier) VolumeRestoreFailed(context.Context, int64, string) {}
func (n *sizeNotifier) VolumeBackupSucceeded(_ context.Context, id, size int64) {
	if n.sizes == nil {
		n.sizes = map[int64]int64{}
	}
	n.sizes[id] = size
}

func TestRunVolumeBackupRoundtrip(t *testing.T) {
	store, dst := newMinioStore(t, "vol", 7)
	eng := &mockVolEngine{} // default archive writes PAYLOAD-123, state Running:0
	svc := New(eng, store, true)
	sn := &sizeNotifier{}
	svc.SetNotifier(sn)
	ctx := context.Background()

	if err := svc.RunVolumeBackup(ctx, 1, time.Now()); err != nil {
		t.Fatalf("RunVolumeBackup: %v", err)
	}

	// Exactly one object under the backup's prefix.
	objs, err := svc.ListObjects(ctx, 1)
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if len(objs) != 1 {
		t.Fatalf("want 1 object, got %d: %+v", len(objs), objs)
	}
	// The run journal gets the stored (compressed) size.
	if got := sn.sizes[1]; got != objs[0].Size || got == 0 {
		t.Fatalf("VolumeBackupSucceeded size = %d, want the stored object's %d", got, objs[0].Size)
	}
	wantPrefix := prefixDir("vol", volKey(42, "data"))
	if got := objs[0].Key; len(got) < len(wantPrefix) || got[:len(wantPrefix)] != wantPrefix {
		t.Fatalf("object key %q not under prefix %q", got, wantPrefix)
	}

	// Drive a restore: the mock VolumeRestore drains the (gunzipped) stream.
	if err := svc.RestoreByID(ctx, 1, objs[0].Key); err != nil {
		t.Fatalf("RestoreByID: %v", err)
	}
	eng.mu.Lock()
	restored := string(eng.restored)
	eng.mu.Unlock()
	if restored != "PAYLOAD-123" {
		t.Fatalf("restored payload = %q, want PAYLOAD-123 (gzip+pipe+S3 roundtrip broken)", restored)
	}

	_ = dst
}

func TestRunVolumeBackupRetention(t *testing.T) {
	_, dst := newMinioStore(t, "vol", 2)
	eng := &mockVolEngine{}
	ctx := t.Context()
	client := s3.NewFromConfig(aws.Config{Region: dst.Region, Credentials: credentials.NewStaticCredentialsProvider(dst.AccessKey, dst.SecretKey, "")}, func(o *s3.Options) { o.BaseEndpoint = &dst.Endpoint; o.UsePathStyle = true })
	if _, err := client.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: &dst.Bucket, VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatal(err)
	}
	pool := testutil.NewTestDB(t)
	var id int64
	err := pool.QueryRow(ctx, `WITH u AS (INSERT INTO users(email,password_hash) VALUES ('owner@example.test','fixture') RETURNING id),
 o AS (INSERT INTO organizations(name,slug,owner_id) SELECT 'Backup test','backup-test',id FROM u RETURNING id),
 p AS (INSERT INTO projects(name,slug,organization_id) SELECT 'Project','project',id FROM o RETURNING id),
 e AS (INSERT INTO environments(name,slug,project_id) SELECT 'Env','env',id FROM p RETURNING id),
 d AS (INSERT INTO destinations(name,organization_id,endpoint,bucket,region,access_key,secret_key)
 SELECT 'Backup',id,$1,$2,$3,$4,$5 FROM o RETURNING id),
 a AS (INSERT INTO applications(environment_id,name,image,domain,port,source_type) SELECT id,'app','fixture','app.example.test',80,'image' FROM e RETURNING id),
 v AS (INSERT INTO app_volumes(application_id,name,mount_path) SELECT id,'data','/data' FROM a RETURNING id)
 INSERT INTO volume_backups(app_volume_id,destination_id,schedule,prefix,requested_prefix,retention,schedule_generation)
 SELECT v.id,d.id,'','vol/.krill-00000000000000000000000000000001','vol',2,1 FROM v,d RETURNING id`, dst.Endpoint, dst.Bucket, dst.Region, dst.AccessKey, dst.SecretKey).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	svc := New(eng, NewDBStore(db.New(pool)), true)
	base := time.Date(2026, 6, 15, 1, 0, 0, 0, time.UTC)
	for i := 0; i < 4; i++ {
		if err := svc.RunVolumeBackup(ctx, id, base.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	objs, err := svc.ListObjects(ctx, id)
	if err != nil || len(objs) != 2 {
		t.Fatalf("want 2 owned objects after retention=2, got %d: %v", len(objs), err)
	}
	for _, o := range objs {
		if !contains(o.Key, "01-02-00Z") && !contains(o.Key, "01-03-00Z") {
			t.Fatalf("unexpected surviving object %q", o.Key)
		}
	}
}

func contains(s, sub string) bool { return bytes.Contains([]byte(s), []byte(sub)) }

func TestVolumeBackupKeyContainment(t *testing.T) {
	store, _ := newMinioStore(t, "vol", 7)
	eng := &mockVolEngine{}
	svc := New(eng, store, true)
	ctx := context.Background()

	// A key that is NOT under prefixDir("vol", "42-data").
	badKey := "vol/999-other/2026-06-15T00-00-00Z.tar.gz"

	if _, err := svc.OpenObject(ctx, 1, badKey); !errors.Is(err, ErrKeyOutsideVolumeBackup) {
		t.Fatalf("OpenObject(badKey) err = %v, want ErrKeyOutsideVolumeBackup", err)
	}
	if err := svc.RestoreByID(ctx, 1, badKey); !errors.Is(err, ErrKeyOutsideVolumeBackup) {
		t.Fatalf("RestoreByID(badKey) err = %v, want ErrKeyOutsideVolumeBackup", err)
	}
	// Restore must not have touched the engine at all.
	if len(eng.callSeq()) != 0 {
		t.Fatalf("engine should not be called on a contained-out key, got %v", eng.callSeq())
	}
}

func TestRestoreQuiescesAndScalesBack(t *testing.T) {
	store, _ := newMinioStore(t, "vol", 7)
	// First, write a real archive object to S3 so the restore download succeeds.
	eng := &mockVolEngine{}
	svc := New(eng, store, true)
	ctx := context.Background()
	if err := svc.RunVolumeBackup(ctx, 1, time.Now()); err != nil {
		t.Fatalf("seed backup: %v", err)
	}
	objs, err := svc.ListObjects(ctx, 1)
	if err != nil || len(objs) != 1 {
		t.Fatalf("seed list: %v objs=%d", err, len(objs))
	}
	key := objs[0].Key

	// Fresh engine to record the restore call order cleanly.
	eng2 := &mockVolEngine{lockApp: 42} // state Running:0 → restore proceeds immediately
	svc2 := New(eng2, store, true)
	if err := svc2.RestoreByID(ctx, 1, key); err != nil {
		t.Fatalf("RestoreByID: %v", err)
	}
	seq := eng2.callSeq()
	// Expect: scale0, (one or more) state, restore, scaleUp.
	assertOrder(t, seq, "scale0", "restore", "scaleUp")
	// The app's restore marker spans the scale-down and the scale-back, so the
	// status heal never takes this zero for a stop; the lock is not held
	// meanwhile (another restore of the app need not wait), and both are free
	// afterwards.
	if len(eng2.restoreLockHeld) != 2 || !eng2.restoreLockHeld[0] || !eng2.restoreLockHeld[1] {
		t.Fatalf("restore marked (lock free) at the scale calls: %v; want at both", eng2.restoreLockHeld)
	}
	if oplock.Held(oplock.AppRestore(42)) || oplock.Marked(oplock.AppRestore(42)) {
		t.Fatal("restore lock or marker left after the restore")
	}

	// Variant: the scale-up's first two attempts fail, then succeed (defer retries).
	eng3 := &mockVolEngine{scaleUpFailFirst: 2}
	svc3 := New(eng3, store, true)
	if err := svc3.RestoreByID(ctx, 1, key); err != nil {
		t.Fatalf("RestoreByID (retry variant): %v", err)
	}
	seq3 := eng3.callSeq()
	scaleUps := 0
	for _, c := range seq3 {
		if c == "scaleUp" {
			scaleUps++
		}
	}
	if scaleUps != 3 {
		t.Fatalf("expected 3 scaleUp attempts (2 fail + 1 success), got %d in %v", scaleUps, seq3)
	}
	assertOrder(t, seq3, "scale0", "restore", "scaleUp")
}

// assertOrder checks that each step appears in seq in the given relative order.
func assertOrder(t *testing.T, seq []string, steps ...string) {
	t.Helper()
	idx := 0
	for _, c := range seq {
		if idx < len(steps) && c == steps[idx] {
			idx++
		}
	}
	if idx != len(steps) {
		t.Fatalf("call order %v does not contain %v in order (matched %d)", seq, steps, idx)
	}
}

// A restore unpacks into the very volume a running backup is streaming out of.
// RunVolumeBackup took the in-flight guard but RestoreByID did not, so the two
// could run at once: the archive captures a half-restored volume, and the
// restore writes under a reader that assumes a quiesced app.
func TestRestoreRejectedWhileBackupInFlight(t *testing.T) {
	store, _ := newMinioStore(t, "vol", 7)

	block := make(chan struct{})
	started := make(chan struct{})
	var startOnce, blockOnce sync.Once
	eng := &mockVolEngine{
		archiveFn: func(out io.Writer) error {
			startOnce.Do(func() { close(started) })
			blockOnce.Do(func() { <-block })
			_, err := out.Write([]byte("PAYLOAD-123"))
			return err
		},
	}
	svc := New(eng, store, true)
	ctx := context.Background()

	done := make(chan error, 1)
	go func() { done <- svc.RunVolumeBackup(ctx, 1, time.Now()) }()
	<-started // backup of id 1 is in-flight

	// A key inside this backup's own prefix, so the containment check passes and
	// the overlap guard is what the assertion actually exercises.
	err := svc.RestoreByID(ctx, 1, "vol/42-data/2026-06-15T00-00-00Z.tar.gz")
	if !errors.Is(err, ErrVolumeBackupRunning) {
		t.Fatalf("restore during backup err = %v, want ErrVolumeBackupRunning", err)
	}

	close(block)
	if err := <-done; err != nil {
		t.Fatalf("backup run: %v", err)
	}
}

func TestRunVolumeBackupInFlight(t *testing.T) {
	store, _ := newMinioStore(t, "vol", 7)

	block := make(chan struct{})
	started := make(chan struct{})
	var startOnce, blockOnce sync.Once
	eng := &mockVolEngine{
		archiveFn: func(out io.Writer) error {
			startOnce.Do(func() { close(started) }) // signal in-flight (first call only)
			blockOnce.Do(func() { <-block })        // hold the FIRST backup in-flight only
			_, err := out.Write([]byte("PAYLOAD-123"))
			return err
		},
	}
	svc := New(eng, store, true)
	ctx := context.Background()

	startedAt := time.Date(2026, 6, 15, 3, 0, 0, 0, time.UTC)
	done := make(chan error, 1)
	go func() { done <- svc.RunVolumeBackup(ctx, 1, startedAt) }()

	<-started // first run is now in-flight (inside VolumeArchive)
	// A second run of the SAME id must be rejected.
	if err := svc.RunVolumeBackup(ctx, 1, startedAt.Add(time.Second)); !errors.Is(err, ErrVolumeBackupRunning) {
		t.Fatalf("second concurrent run err = %v, want ErrVolumeBackupRunning", err)
	}

	close(block) // let the first finish
	if err := <-done; err != nil {
		t.Fatalf("first run: %v", err)
	}

	// After it finished, a fresh run is allowed again.
	if err := svc.RunVolumeBackup(ctx, 1, startedAt.Add(time.Second)); err != nil {
		t.Fatalf("post-finish run: %v", err)
	}
}

// InFlight lets the self-updater see whether a volume backup or restore is
// running anywhere right now, so it can refuse to restart Krill mid-run.
func TestInFlight(t *testing.T) {
	store, _ := newMinioStore(t, "vol", 7)

	fresh := New(&mockVolEngine{}, store, true)
	if got := fresh.InFlight(); got != 0 {
		t.Fatalf("InFlight on a fresh service = %d, want 0", got)
	}

	block := make(chan struct{})
	started := make(chan struct{})
	var startOnce, blockOnce sync.Once
	eng := &mockVolEngine{
		archiveFn: func(out io.Writer) error {
			startOnce.Do(func() { close(started) })
			blockOnce.Do(func() { <-block })
			_, err := out.Write([]byte("PAYLOAD-123"))
			return err
		},
	}
	svc := New(eng, store, true)
	ctx := context.Background()

	done := make(chan error, 1)
	go func() { done <- svc.RunVolumeBackup(ctx, 1, time.Now()) }()

	<-started // backup is now in-flight (inside VolumeArchive)
	if got := svc.InFlight(); got != 1 {
		t.Fatalf("InFlight while a backup runs = %d, want 1", got)
	}

	close(block) // let it finish
	if err := <-done; err != nil {
		t.Fatalf("backup run: %v", err)
	}

	if got := svc.InFlight(); got != 0 {
		t.Fatalf("InFlight after the backup finished = %d, want 0", got)
	}
}

// See the backup package's TestStartRefusesWhileRunning.
func TestStartRefusesWhileRunning(t *testing.T) {
	svc := New(nil, nil, false)
	release, ok := svc.claim(1)
	if !ok {
		t.Fatal("setup: claim")
	}
	defer release()
	if err := svc.StartVolumeBackup(1, time.Now(), time.Minute); !errors.Is(err, ErrVolumeBackupRunning) {
		t.Fatalf("StartVolumeBackup: want ErrVolumeBackupRunning, got %v", err)
	}
	if err := svc.StartRestore(1, "k", time.Minute); !errors.Is(err, ErrVolumeBackupRunning) {
		t.Fatalf("StartRestore: want ErrVolumeBackupRunning, got %v", err)
	}
}
