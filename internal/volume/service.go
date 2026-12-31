package volume

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/proshik/krill/internal/backup"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/oplock"
)

var (
	ErrVolumeBackupRunning    = errors.New("volume backup already running")
	ErrKeyOutsideVolumeBackup = errors.New("object key is outside this volume backup's prefix")
)

// quiesceTimeout bounds how long restore waits for the app to scale to 0.
const quiesceTimeout = 60 * time.Second

// VolEngine is the slice of docker.Engine the volume backup service needs.
type VolEngine interface {
	VolumeArchive(ctx context.Context, volumeName string, out io.Writer, swarmNodeID string) error
	VolumeRestore(ctx context.Context, volumeName string, in io.Reader, swarmNodeID string) error
	ServiceScale(ctx context.Context, name string, replicas uint64) error
	ServiceState(ctx context.Context, name string) (docker.ServiceState, error)
}

// Notifier is the optional backup-failure sink (implemented by *notify.Service).
// The id is a volume_backups id, resolved by the notifier against that table.
type Notifier interface {
	VolumeBackupFailed(ctx context.Context, volumeBackupID int64, reason string)
	// VolumeRestoreFailed alerts like a failed backup but is no backup run:
	// the digest's journal must not count it.
	VolumeRestoreFailed(ctx context.Context, volumeBackupID int64, reason string)
	// VolumeBackupSucceeded is told the stored size (bytes) of a successful run.
	VolumeBackupSucceeded(ctx context.Context, volumeBackupID, sizeBytes int64)
}

type VolumeService struct {
	eng          VolEngine
	store        VolumeStore
	notifier     Notifier
	allowPrivate bool // KRILL_ALLOW_PRIVATE_EGRESS: disables the SSRF egress guard on S3 traffic
	mu           sync.Mutex
	inFlight     map[int64]bool
}

func New(eng VolEngine, store VolumeStore, allowPrivate bool) *VolumeService {
	return &VolumeService{eng: eng, store: store, allowPrivate: allowPrivate, inFlight: map[int64]bool{}}
}

func (s *VolumeService) SetNotifier(n Notifier) { s.notifier = n }

// InFlight reports how many backups or restores are running right now. The
// self-updater refuses to restart Krill while any are.
func (s *VolumeService) InFlight() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.inFlight)
}

// Running reports whether a backup or restore of id is under way.
func (s *VolumeService) Running(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inFlight[id]
}

func volKey(appID int64, volumeName string) string {
	return strconv.FormatInt(appID, 10) + "-" + volumeName
}

func prefixDir(prefix, key string) string {
	if prefix != "" {
		return prefix + "/" + key + "/"
	}
	return key + "/"
}

func keyFor(prefix, key string, now time.Time) string {
	return prefixDir(prefix, key) + now.UTC().Format("2006-01-02T15-04-05Z") + ".tar.gz"
}

func objectsToDelete(objs []backup.Object, keep int) []backup.Object {
	if keep < 1 {
		keep = 1
	}
	if len(objs) <= keep {
		return nil
	}
	return objs[keep:]
}

// claim reserves volBackupID for one backup or restore. It returns false when
// one is already running; otherwise release must be called when it ends.
func (s *VolumeService) claim(volBackupID int64) (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlight[volBackupID] {
		return nil, false
	}
	s.inFlight[volBackupID] = true
	return func() { s.mu.Lock(); delete(s.inFlight, volBackupID); s.mu.Unlock() }, true
}

// start claims volBackupID and runs op in the background on a detached
// context bounded by timeout, so the caller learns right away whether it
// started instead of reporting "started" for a run that then lost the claim.
func (s *VolumeService) start(volBackupID int64, timeout time.Duration, what string, op func(context.Context) error) error {
	release, ok := s.claim(volBackupID)
	if !ok {
		return ErrVolumeBackupRunning
	}
	go func() {
		defer release()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if err := op(ctx); err != nil {
			slog.Error("volume "+what+" failed", "err", err, "vb_id", volBackupID)
		}
	}()
	return nil
}

// StartVolumeBackup is RunVolumeBackup in the background: ErrVolumeBackupRunning
// when a backup or restore of volBackupID is already running.
func (s *VolumeService) ReserveSchedule(id int64) (func(), bool) { return s.claim(id) }

func (s *VolumeService) StartVolumeBackup(volBackupID int64, now time.Time, timeout time.Duration) error {
	return s.StartVolumeBackupChecked(context.Background(), volBackupID, now, timeout, nil)
}

func (s *VolumeService) StartVolumeBackupChecked(req context.Context, volBackupID int64, now time.Time, timeout time.Duration, checkPolicy func(context.Context) error) error {
	release, ok := s.claim(volBackupID)
	if !ok {
		return ErrVolumeBackupRunning
	}
	check, cancel := context.WithTimeout(req, 5*time.Second)
	defer cancel()
	scope, releaseScope, err := backup.ReserveRuntimeScope(check, s.store, "volume", volBackupID)
	if err != nil {
		release()
		return err
	}
	if checkPolicy != nil {
		if err := checkPolicy(check); err != nil {
			releaseScope()
			release()
			return err
		}
	}
	go func() {
		defer release()
		defer releaseScope()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if err := s.runVolumeBackup(ctx, volBackupID, now, scope); err != nil {
			slog.Error("volume backup failed", "backup_id", volBackupID)
		}
	}()
	return nil
}

// StartRestore is RestoreByID in the background, with StartVolumeBackup's contract.
func (s *VolumeService) StartRestore(volBackupID int64, key string, timeout time.Duration) error {
	return s.start(volBackupID, timeout, "restore", func(ctx context.Context) error {
		return s.restoreByID(ctx, volBackupID, key)
	})
}

// RunVolumeBackup archives the volume (hot, read-only mount), uploads it, then
// enforces count-based retention. Overlapping runs of the same backup are rejected.
func (s *VolumeService) RunVolumeBackup(ctx context.Context, volBackupID int64, now time.Time) error {
	release, ok := s.claim(volBackupID)
	if !ok {
		return ErrVolumeBackupRunning
	}
	defer release()
	scope, releaseScope, err := backup.ReserveRuntimeScope(ctx, s.store, "volume", volBackupID)
	if err != nil {
		return err
	}
	defer releaseScope()
	return s.runVolumeBackup(ctx, volBackupID, now, scope)
}

func (s *VolumeService) runVolumeBackup(ctx context.Context, volBackupID int64, now time.Time, scope backup.RuntimeScope) error {
	b, err := s.store.GetVolumeBackup(ctx, volBackupID)
	if err != nil {
		return err
	}
	t, err := s.store.GetVolTarget(ctx, b.AppVolumeID)
	if err != nil {
		return s.fail(ctx, volBackupID, now, err)
	}
	dst, err := s.store.GetDestination(ctx, b.DestinationID)
	if err != nil {
		return s.fail(ctx, volBackupID, now, err)
	}
	key := keyFor(b.Prefix, volKey(t.AppID, t.VolumeName), now)
	if scope.Dir != "" && (scope.Dir != prefixDir(b.Prefix, volKey(t.AppID, t.VolumeName)) || scope.Bucket != dst.Bucket) {
		return s.fail(ctx, volBackupID, now, backup.ErrUnsafeSchedule)
	}

	pr, pw := io.Pipe()
	go func() {
		gz := gzip.NewWriter(pw)
		if aerr := s.eng.VolumeArchive(ctx, docker.VolumeName(t.AppID, t.VolumeName), gz, ""); aerr != nil {
			_ = gz.Close()
			pw.CloseWithError(aerr)
			return
		}
		if cerr := gz.Close(); cerr != nil {
			pw.CloseWithError(cerr)
			return
		}
		pw.Close()
	}()
	counted := &backup.CountingReader{R: pr}
	if uerr := backup.UploadScheduleObject(ctx, dst, key, counted, scope.Owner, s.allowPrivate); uerr != nil {
		pr.CloseWithError(uerr)
		return s.fail(ctx, volBackupID, now, uerr)
	}
	note := backup.PruneScheduleArchives(ctx, dst, scope, ".tar.gz", key, b.Retention, s.allowPrivate)
	if err := s.store.SetVolumeBackupResult(ctx, volBackupID, now, "ok", note); err != nil {
		return err
	}
	if s.notifier != nil {
		s.notifier.VolumeBackupSucceeded(ctx, volBackupID, counted.N)
	}
	return nil
}

// resultWriteTimeout bounds recording a failed run's result.
const resultWriteTimeout = 10 * time.Second

func (s *VolumeService) fail(ctx context.Context, id int64, now time.Time, err error) error {
	// A run that failed because its deadline passed must still record the
	// failure, or the previous "ok" would stand for it: the write gets a
	// context of its own, bounded so a stalled database cannot hold the run's
	// claim (and keep the backup "running") indefinitely.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resultWriteTimeout)
	defer cancel()
	if werr := s.store.SetVolumeBackupResult(wctx, id, now, "error", err.Error()); werr != nil {
		slog.Error("volume backup: could not record the failed run", "vb_id", id, "err", werr)
	}
	if s.notifier != nil {
		s.notifier.VolumeBackupFailed(ctx, id, err.Error())
	}
	return err
}

func (s *VolumeService) ListObjects(ctx context.Context, volBackupID int64) ([]backup.Object, error) {
	b, t, dst, err := s.resolve(ctx, volBackupID)
	if err != nil {
		return nil, err
	}
	return backup.List(ctx, dst, prefixDir(b.Prefix, volKey(t.AppID, t.VolumeName)), s.allowPrivate)
}

func (s *VolumeService) OpenObject(ctx context.Context, volBackupID int64, key string) (io.ReadCloser, error) {
	b, t, dst, err := s.resolve(ctx, volBackupID)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(key, prefixDir(b.Prefix, volKey(t.AppID, t.VolumeName))) {
		return nil, ErrKeyOutsideVolumeBackup
	}
	return backup.Download(ctx, dst, key, s.allowPrivate)
}

func (s *VolumeService) RestoreByID(ctx context.Context, volBackupID int64, key string) error {
	// Share the backup's in-flight guard: a restore unpacks into the very volume
	// a running backup streams out of, so letting them overlap archives a
	// half-restored volume and writes under a reader that assumes a quiesced app.
	release, ok := s.claim(volBackupID)
	if !ok {
		return ErrVolumeBackupRunning
	}
	defer release()
	return s.restoreByID(ctx, volBackupID, key)
}

func (s *VolumeService) restoreByID(ctx context.Context, volBackupID int64, key string) error {
	b, t, dst, err := s.resolve(ctx, volBackupID)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(key, prefixDir(b.Prefix, volKey(t.AppID, t.VolumeName))) {
		return ErrKeyOutsideVolumeBackup
	}
	return s.restore(ctx, volBackupID, dst, t, key)
}

func (s *VolumeService) resolve(ctx context.Context, volBackupID int64) (VolBackupRow, VolTarget, backup.Destination, error) {
	b, err := s.store.GetVolumeBackup(ctx, volBackupID)
	if err != nil {
		return VolBackupRow{}, VolTarget{}, backup.Destination{}, err
	}
	t, err := s.store.GetVolTarget(ctx, b.AppVolumeID)
	if err != nil {
		return VolBackupRow{}, VolTarget{}, backup.Destination{}, err
	}
	dst, err := s.store.GetDestination(ctx, b.DestinationID)
	if err != nil {
		return VolBackupRow{}, VolTarget{}, backup.Destination{}, err
	}
	return b, t, dst, nil
}

// Restore quiesces the app (scale 0 → wait Running==0), extracts the archive
// into the volume, then scales back. The scale-back runs even on failure, with
// retries + an alert, so the app is never left down.
func (s *VolumeService) Restore(ctx context.Context, dst backup.Destination, t VolTarget, key string) error {
	return s.restore(ctx, 0, dst, t, key)
}

// restore is Restore with the volume backup id the alert of a failed
// scale-up is filed under (0: no alert target known).
func (s *VolumeService) restore(ctx context.Context, volBackupID int64, dst backup.Destination, t VolTarget, key string) error {
	// Marked until the scale-back below has run (defers run last-in first-out),
	// so the status heal never reads this zero as a stop. The lock is only
	// waited for while a heal reads and writes this app (seconds at most).
	name := oplock.AppRestore(t.AppID)
	if err := oplock.Acquire(ctx, name); err != nil {
		return err
	}
	unmark := oplock.Mark(name)
	oplock.Release(name)
	defer unmark()
	if err := s.eng.ServiceScale(ctx, t.ServiceName, 0); err != nil {
		return err
	}
	defer func() {
		for i := 0; i < 3; i++ {
			if err := s.eng.ServiceScale(context.WithoutCancel(ctx), t.ServiceName, t.Replicas); err == nil {
				return
			}
			time.Sleep(2 * time.Second)
		}
		slog.Error("volume restore: app left scaled to 0 (scale-up failed)", "service", t.ServiceName, "replicas", t.Replicas)
		if s.notifier != nil && volBackupID != 0 {
			// WithoutCancel: this alert matters most exactly when the parent ctx
			// is already dead (the restore timed out / client disconnected).
			// The id is the volume backup's: the notifier resolves the owner
			// from volume_backups (it used to get the app volume's id).
			s.notifier.VolumeRestoreFailed(context.WithoutCancel(ctx), volBackupID, "volume restore: scale-up failed, app is down")
		}
	}()

	qctx, cancel := context.WithTimeout(ctx, quiesceTimeout)
	defer cancel()
	for {
		st, err := s.eng.ServiceState(qctx, t.ServiceName)
		if err != nil {
			return err
		}
		if st.Running == 0 {
			break
		}
		select {
		case <-qctx.Done():
			return errors.New("app " + t.ServiceName + " did not quiesce for restore")
		case <-time.After(500 * time.Millisecond):
		}
	}

	rc, err := backup.Download(ctx, dst, key, s.allowPrivate)
	if err != nil {
		return err
	}
	defer rc.Close()
	gz, err := gzip.NewReader(rc)
	if err != nil {
		return err
	}
	defer gz.Close()
	return s.eng.VolumeRestore(ctx, docker.VolumeName(t.AppID, t.VolumeName), gz, "")
}
