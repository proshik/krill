package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/semver"

	"github.com/proshik/krill/internal/buildinfo"
	"github.com/proshik/krill/internal/firewall"
	"github.com/proshik/krill/internal/netguard"
)

// Phase is the state of the self-update job.
type Phase string

const (
	PhaseIdle        Phase = "idle"
	PhaseDownloading Phase = "downloading"
	PhaseVerifying   Phase = "verifying"
	PhaseInstalling  Phase = "installing"
	PhaseRestarting  Phase = "restarting"
	PhaseFailed      Phase = "failed"
	PhaseBackingUp   Phase = "backing_up"
)

// Active reports whether a job is in progress in this phase. Restarting
// counts: the job succeeded and the process is about to be replaced.
func (p Phase) Active() bool {
	switch p {
	case PhaseDownloading, PhaseVerifying, PhaseBackingUp, PhaseInstalling, PhaseRestarting:
		return true
	}
	return false
}

// Status is a snapshot of the current (or last) self-update job.
type Status struct {
	OperationID     string
	Phase           Phase
	Tag             string // the version being installed (or rolled back to)
	Err             error  // set when Phase is PhaseFailed
	StartedAt       time.Time
	restartDeadline time.Time
}

// Result is the outcome of the previous process's update, as found on disk
// by ConfirmStartup.
type Result struct {
	From, To string
	OK       bool
	Reason   string // "" (updated), "reverted", "interrupted", "rollback"
}

var (
	ErrUnsupported = errors.New("selfupdate: self-update is not supported on this host")
	ErrJobRunning  = errors.New("selfupdate: an update is already in progress")
	ErrInvalidTag  = errors.New("selfupdate: invalid release tag")
	ErrCheckFailed = errors.New("selfupdate: last release check failed")
	ErrNotLatest   = errors.New("selfupdate: the latest release changed, check again")
	ErrNotNewer    = errors.New("selfupdate: the release is not newer than the running version")
	ErrPending     = errors.New("selfupdate: a previous update is still waiting for confirmation")
	ErrNoPrevious  = errors.New("selfupdate: no previous version to roll back to")
)

// BusyError refuses an update or rollback while other work that a restart
// would interrupt is in flight. Reason is a short machine code supplied by
// the busy callback (e.g. "deploy").
type BusyError struct{ Reason string }

func (e *BusyError) Error() string {
	return "selfupdate: busy: " + e.Reason
}

// SnapshotFunc backs up Krill's own state right before an update installs
// the release to (from is the running version). It reports whether a
// snapshot was taken: false with a nil error means the state backup is not
// configured or is paused, and the update goes ahead without one. A
// *BusyError (its slot is taken by another run) is passed through as is; any
// other error blocks the update.
type SnapshotFunc func(ctx context.Context, from, to string) (bool, error)

// SnapshotError fails an update whose pre-update state snapshot failed.
// Nothing on the host has changed when it is returned.
type SnapshotError struct{ Err error }

func (e *SnapshotError) Error() string {
	return "selfupdate: state snapshot failed: " + e.Err.Error()
}

func (e *SnapshotError) Unwrap() error { return e.Err }

// Updater installs a newer Krill release over the running binary, guarded by
// a dead-man timer that puts the previous binary back unless the new process
// confirms its own startup (ConfirmStartup).
type Updater struct {
	runner  firewall.Runner
	checker *Checker
	repo    string
	busy    func(context.Context) string

	// snapshot, when set, backs up Krill's state before an install (see
	// SetSnapshot).
	snapshot SnapshotFunc

	// Everything below is overridden directly by tests in this package;
	// there are deliberately no exported setters.
	baseURL     string
	client      *http.Client
	current     string
	hostFS      fs.FS
	binPath     string
	runDir      string
	unitDir     string
	unit        string
	revertUnit  string
	restartUnit string
	revertDelay time.Duration
	jobTimeout  time.Duration
	stopBackoff time.Duration // ConfirmStartup sleeps stopBackoff*attempt between stop-timer retries
	confirmWait time.Duration // how long ConfirmStartup waits for the job slot before going ahead without it
	confirmPoll time.Duration // how often it retries the slot meanwhile
	execVersion func(ctx context.Context, path string) (string, error)
	freeBytes   func(dir string) (uint64, error)
	goos        string
	goarch      string
	getenv      func(string) string
	getppid     func() int
	geteuid     func() int
	now         func() time.Time

	metadataTimeout time.Duration
	snapshotTimeout time.Duration

	admission chan struct{}
	mu        sync.Mutex
	status    Status
	claimed   bool // a Start/Rollback passed the job-active check and owns the job slot
	stateWork bool
	last      *Result
	prevCache prevVersionCache
	wg        sync.WaitGroup
}

// NewUpdater creates an Updater. runner executes host shell commands (the
// same firewall.LocalRunner the control-plane firewall uses); checker supplies
// the cached latest release Start insists on; repo is "owner/repo";
// allowPrivate is forwarded to the netguard egress guard; busy, when non-nil,
// returns a non-empty reason while a restart must not happen.
func NewUpdater(runner firewall.Runner, checker *Checker, repo string, allowPrivate bool,
	busy func(context.Context) string) *Updater {
	bin := ""
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			bin = resolved
		}
	}
	unit := ""
	if data, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		unit = unitFromCgroup(string(data))
	}
	if unit == "" {
		unit = "krill.service"
	}
	return &Updater{
		admission: make(chan struct{}, 1),
		runner:    runner,
		checker:   checker,
		repo:      repo,
		busy:      busy,
		baseURL:   "https://github.com",
		client: &http.Client{
			// Release downloads redirect to GitHub's object storage; the
			// redirect target is dialed through the same egress guard.
			Transport: &http.Transport{
				DialContext:           netguard.DialContext(allowPrivate),
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
			},
		},
		current:     buildinfo.String(),
		hostFS:      os.DirFS("/"),
		binPath:     bin,
		runDir:      hostUpdateRunDir,
		unitDir:     "/etc/systemd/system",
		unit:        unit,
		revertUnit:  "krill-update-revert",
		restartUnit: "krill-update-restart",
		revertDelay: 10 * time.Minute,
		jobTimeout:  25 * time.Minute, // a slow download plus a full pre-update snapshot
		stopBackoff: time.Second,
		confirmWait: time.Minute,
		confirmPoll: 50 * time.Millisecond,
		execVersion: runVersion,
		freeBytes:   diskFree,
		goos:        runtime.GOOS,
		goarch:      runtime.GOARCH,
		getenv:      os.Getenv,
		getppid:     os.Getppid,
		geteuid:     os.Geteuid,
		now:         time.Now,
		status:      Status{Phase: PhaseIdle},

		metadataTimeout: 20 * time.Second,
		snapshotTimeout: 10 * time.Minute,
	}
}

// SetSnapshot installs the pre-update state snapshot. Call it once, before
// the server starts serving; nil (the default) installs without a snapshot.
// A rollback never takes one: it runs no migrations.
func (u *Updater) SetSnapshot(fn SnapshotFunc) {
	u.mu.Lock()
	u.snapshot = fn
	u.mu.Unlock()
}

// Status returns a snapshot of the current or last job.
func (u *Updater) Status() Status {
	u.mu.Lock()
	defer u.mu.Unlock()
	st := u.status
	if st.Phase == "" {
		st.Phase = PhaseIdle
	}
	return st
}

// LastResult returns what ConfirmStartup found about the previous process's
// update, and false when there was nothing to report.
func (u *Updater) LastResult() (Result, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.last == nil {
		return Result{}, false
	}
	return *u.last, true
}

// claim takes the single job slot. It fails while another Start/Rollback is
// validating or running, and after a job reached Restarting (the process is
// about to be replaced). Holding the slot through the remaining refusal
// checks — instead of flipping the phase early — keeps Status from showing a
// job that is then refused.
func (u *Updater) claim() bool { return u.claimJob() == nil }

func (u *Updater) claimJob() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.claimed || u.status.Phase.Active() {
		return ErrJobRunning
	}
	if u.stateWork {
		return &BusyError{Reason: "state_backup"}
	}
	u.claimed = true
	return nil
}

// ReserveStateBackup shares admission with install/rollback before a phase is visible.
func (u *Updater) ReserveStateBackup() (func(), bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.claimed || u.stateWork || u.status.Phase.Active() || updatePending(u.runDir) {
		return nil, false
	}
	u.stateWork = true
	return func() {
		u.mu.Lock()
		u.stateWork = false
		u.mu.Unlock()
	}, true
}

func (u *Updater) release() {
	u.mu.Lock()
	u.claimed = false
	u.mu.Unlock()
}

func (u *Updater) setPhase(p Phase) {
	u.mu.Lock()
	u.status.Phase = p
	u.mu.Unlock()
}

// Busy returns the reason an update or rollback would be refused right now
// because of other work in flight ("deploy", "backup", ...), or "" when
// nothing is running or no busy callback is wired. The UI uses it to disable
// its buttons and say why; ctx bounds the check.
func (u *Updater) Busy(ctx context.Context) string {
	if u.busy == nil {
		return ""
	}
	return u.busy(ctx)
}

// busyReason asks the busy callback, bounded so a stuck database cannot hang
// a Start.
func (u *Updater) busyReason(ctx context.Context) string {
	if u.busy == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return u.busy(ctx)
}

// Start validates an update to tag and, when every check passes, runs the
// install job in the background (watch it through Status). Check the release
// before even probing writable directories or creating the host lock.
// The job asks the busy callback once more after the download,
// before it changes anything on the host, and fails with a *BusyError
// (reported through Status) if work has started in the meantime.
func (u *Updater) Start(tag string) error {
	return u.begin(context.Background(), Operation{Action: "install", From: u.current, To: tag}, nil)
}

// Rollback swaps the running binary with the previous release. No revert
// timer: the target already ran here and a timer would bring the broken one back.
func (u *Updater) Rollback() error {
	return u.begin(context.Background(), Operation{Action: "rollback", From: u.current}, nil)
}

func (u *Updater) begin(ctx context.Context, op Operation, admit Admission) error {
	if op.Action == "install" {
		if u.checker == nil {
			return ErrNotLatest
		}
		if err := u.checker.State().InstallError(u.current, op.To); err != nil {
			return err
		}
	}
	if ok, reason := u.Supported(); !ok {
		return fmt.Errorf("%w: %s", ErrUnsupported, reason)
	}
	if err := u.claimJob(); err != nil {
		return err
	}
	lock, err := lockHostUpdates(u.runDir)
	if err != nil {
		u.release()
		return err
	}
	launched := false
	defer func() {
		if !launched {
			_ = lock.Close()
			u.release()
		}
	}()
	if updatePending(u.runDir) {
		return ErrPending
	}
	var previous prevVersionCache
	if op.Action == "rollback" {
		previous, err = u.checkRollback(ctx)
		if err != nil {
			return err
		}
		if op.ID != "" && op.To != previous.version {
			return ErrTargetChanged
		}
		op.To = previous.version
	}
	reason := u.busyReason(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if reason != "" {
		return &BusyError{Reason: reason}
	}
	var checked CheckState
	phase := PhaseInstalling
	save := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if op.Action == "install" {
			checked = u.checker.State()
			if err := checked.InstallError(u.current, op.To); err != nil {
				return err
			}
			phase = PhaseDownloading
		}
		if op.ID != "" {
			return u.reserve(ctx, op)
		}
		return nil
	}
	if op.ID == "" {
		err = save()
	} else {
		if !ValidTag(u.current) || !buildinfo.IsRelease(u.current) {
			return ErrUnsupported
		}
		err = admit(save)
	}
	if err != nil {
		return err
	}
	slog.Info("self-update started", "action", op.Action, "from", op.From, "to", op.To, "operation_id", op.ID)
	launched = true
	u.launch(phase, op, func(ctx context.Context) error {
		defer lock.Close()
		if op.Action == "rollback" {
			return u.rollback(ctx, previous)
		}
		return u.install(ctx, checked)
	})
	return nil
}

func (u *Updater) checkRollback(ctx context.Context) (prevVersionCache, error) {
	prev := u.binPath + prevSuffix
	fi, err := os.Lstat(prev)
	if err != nil || !fi.Mode().IsRegular() {
		return prevVersionCache{}, ErrNoPrevious
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := u.execVersion(ctx, prev)
	if ctx.Err() != nil {
		return prevVersionCache{}, ctx.Err()
	}
	version, ok := parseVersion(out)
	if err != nil || !ok || !u.olderThanCurrent(version) {
		return prevVersionCache{}, ErrNoPrevious
	}
	return prevVersionCache{info: fi, version: version, ok: true}, nil
}

// launch records the job's start and runs job in a goroutine with the job
// timeout. The caller holds the job slot; launch hands it to the goroutine,
// which gives it back when the job ends.
func (u *Updater) launch(phase Phase, op Operation, job func(context.Context) error) {
	u.mu.Lock()
	u.status = Status{Phase: phase, OperationID: op.ID, Tag: op.To, StartedAt: u.now()}
	u.mu.Unlock()

	u.wg.Add(1)
	go func() {
		defer u.wg.Done()
		defer u.release()
		ctx, cancel := context.WithTimeout(context.Background(), u.jobTimeout)
		defer cancel()
		if err := job(ctx); err != nil {
			u.mu.Lock()
			phase := u.status.Phase
			u.status.Phase = PhaseFailed
			u.status.Err = err
			u.mu.Unlock()
			reason := FailureReason(err)
			// A failed swap or systemd call may have taken effect. Leave the
			// reservation unknown unless a later startup supplies evidence.
			if phase != PhaseRestarting && (phase != PhaseInstalling || reason != "update_failed") {
				u.finish(op.ID, op.Action, op.From, op.To, "failed", reason)
			}
			slog.Error("self-update failed", "action", op.Action, "operation_id", op.ID, "to", op.To, "phase", phase, "reason", reason, "detail", FailureDetail(err))
		}
	}()
}

// Previous returns the version <bin>.prev reports ("v0.1.3"), or false when
// there is no previous binary, it does not report a release version, or that
// version is not older than the running one. The parsed version is cached per
// file so page renders do not exec it every time.
func (u *Updater) Previous(ctx context.Context) (string, bool) {
	prev := u.RollbackBinary(ctx)
	if prev.Kind != RollbackRelease || !u.olderThanCurrent(prev.Version) {
		return "", false
	}
	return prev.Version, true
}

// prevVersion is the release version prev (described by fi) reports through
// `--version`, false when it reports none or the run fails. It is cached per
// file, failures included, so page renders do not exec it every time.
func (u *Updater) prevVersion(ctx context.Context, prev string, fi os.FileInfo) (string, bool) {
	u.mu.Lock()
	cache := u.prevCache
	u.mu.Unlock()
	if cache.matches(fi) {
		return cache.version, cache.ok
	}
	out, err := u.execVersion(ctx, prev)
	version, ok := parseVersion(out)
	if err != nil {
		version, ok = "", false
	}
	// A run cut short by the caller says nothing about the file.
	if ctx.Err() == nil {
		u.mu.Lock()
		u.prevCache = prevVersionCache{info: fi, version: version, ok: ok}
		u.mu.Unlock()
	}
	return version, ok
}

// What <bin>.prev is, for RollbackBinary.
const (
	// RollbackAbsent: there is no <bin>.prev, so nothing to roll back to.
	RollbackAbsent = "absent"
	// RollbackRelease: <bin>.prev reports a release version.
	RollbackRelease = "release"
	// RollbackUnknown: it cannot be told — the running binary's path is not
	// known, the file cannot be read, or its --version fails, times out or
	// prints no "krill vX.Y.Z".
	RollbackUnknown = "unknown"
)

// RollbackBinary is the binary both Roll back and the automatic revert put
// back, as RollbackBinary found it.
type RollbackBinary struct {
	Kind    string // RollbackAbsent | RollbackRelease | RollbackUnknown
	Version string // set for RollbackRelease
}

// RollbackBinary reports what <bin>.prev is. Unlike Previous it tells a
// missing file from one that cannot be read and does not compare the version
// with the running one: a caller that must not let a rollback land on a
// release older than some version decides from the kind and the version.
func (u *Updater) RollbackBinary(ctx context.Context) RollbackBinary {
	if u.binPath == "" {
		return RollbackBinary{Kind: RollbackUnknown}
	}
	prev := u.binPath + prevSuffix
	fi, err := os.Lstat(prev)
	if errors.Is(err, fs.ErrNotExist) {
		return RollbackBinary{Kind: RollbackAbsent}
	}
	if err != nil || !fi.Mode().IsRegular() {
		return RollbackBinary{Kind: RollbackUnknown}
	}
	version, ok := u.prevVersion(ctx, prev, fi)
	if !ok {
		return RollbackBinary{Kind: RollbackUnknown}
	}
	return RollbackBinary{Kind: RollbackRelease, Version: version}
}

// olderThanCurrent reports whether version, a release tag, is strictly older
// than the running version. The rollback guarantee covers only going back to
// an earlier release: a <bin>.prev left from an update several releases ago,
// with the binary since replaced some other way, may be the running version
// or newer. A running version that is not valid semver (a "dev" build) ranks
// below every release, so nothing counts as older than it.
func (u *Updater) olderThanCurrent(version string) bool {
	return semver.Compare(version, u.current) < 0
}

// parseVersion extracts the version from `krill --version` output: the first
// line must be exactly "krill vX.Y.Z".
func parseVersion(out string) (string, bool) {
	v, found := strings.CutPrefix(firstLine(out), "krill ")
	if !found || !ValidTag(v) {
		return "", false
	}
	return v, true
}

// firstLine returns the first line of s with surrounding space trimmed.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

// truncate shortens s to at most n runes.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
