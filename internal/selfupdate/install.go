package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	maxChecksumsBytes = 64 << 10
	maxAssetBytes     = 256 << 20
	// freeSpaceMargin is kept free on top of the binary itself.
	freeSpaceMargin = 16 << 20
	// cleanupTimeout bounds the failure cleanup, which runs on a fresh
	// context because the job's own may be what expired.
	cleanupTimeout = 90 * time.Second
)

// install is the update job. The rename of the staged binary onto binPath is
// the point of no return: a failure before it leaves the installation as it
// was, a failure after it (the restart) puts the old binary back. Both are
// handled by the one deferred cleanup below.
func (u *Updater) install(ctx context.Context, checked CheckState) (err error) {
	tag := checked.Latest.Tag
	bin := u.binPath
	dir := filepath.Dir(bin)
	prev := bin + prevSuffix
	tmp := filepath.Join(dir, ".krill-"+tag+".tmp")
	pending := u.markerPath(pendingMarkerName)
	asset := "krill-linux-" + u.goarch
	assets := releaseAssets{
		client:  u.client,
		baseURL: strings.TrimRight(u.baseURL, "/") + "/" + u.repo + "/releases/download/" + tag + "/",
		current: u.current,
	}
	// 1. Assets can change after discovery. Use one fresh listing for the
	// requirements and the binary, before even cleaning up old staged files.
	mctx, cancel := context.WithTimeout(ctx, u.metadataTimeout)
	sums, req, err := assets.metadata(mctx, tag)
	cancel()
	want, ok := sums[asset]
	if err == nil && !ok {
		err = fmt.Errorf("checksums.txt has no entry for %s", asset)
	}
	if err := u.checker.applyRecheck(checked, req, err); err != nil {
		return err
	}

	var timerArmed, markerWritten, prevLinked, swapped bool
	defer func() {
		if err == nil {
			return
		}
		cctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		if swapped {
			if rerr := os.Rename(prev, bin); rerr != nil {
				// Leave the timer and the marker alone: the revert script is
				// now the only thing that can still put the old binary back.
				slog.Error("self-update: restoring the previous binary failed; leaving the revert timer armed",
					"path", bin, "err", rerr)
				return
			}
			if serr := syncDir(dir); serr != nil {
				slog.Error("self-update: syncing the binary directory failed", "dir", dir, "err", serr)
			}
		} else {
			removeFile(tmp)
			if prevLinked {
				// Only a second name for the running binary; keeping it would
				// offer a "rollback" to the version already running.
				removeFile(prev)
			}
		}
		if timerArmed {
			if serr := u.runCmd(cctx, u.stopTimerCmd()); serr != nil {
				slog.Error("self-update: cancelling the revert timer failed", "unit", u.revertUnit, "detail", FailureDetail(serr))
			}
		}
		if markerWritten {
			removeFile(pending)
		}
	}()

	// 2. Staged files from a dead job are garbage.
	removeStaged(dir)

	// 3-4. The binary, staged next to the installed one.
	got, err := u.download(ctx, assets, asset, tmp)
	if err != nil {
		return err
	}
	u.setPhase(PhaseVerifying)
	if got != want {
		return fmt.Errorf("%w for %s", errChecksumMismatch, asset)
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return fmt.Errorf("making the new binary executable: %w", err)
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("syncing %s: %w", dir, err)
	}

	// 5. It must start and report exactly the release we asked for.
	if err := u.smokeTest(ctx, tmp, tag); err != nil {
		return fmt.Errorf("%w: %w", errSmokeTest, err)
	}

	// Start checked for work a restart would cut short, but the download
	// took a while and a deploy or a restore may have begun since. This is
	// the last moment nothing on the host has changed yet, so ask again.
	if reason := u.busyReason(ctx); reason != "" {
		return &BusyError{Reason: reason}
	}

	// Back up Krill's state before the new binary can migrate it. Still
	// nothing on the host has changed, so a failure needs no cleanup beyond
	// the deferred one; it blocks the update.
	u.mu.Lock()
	snapshot := u.snapshot
	u.mu.Unlock()
	if snapshot != nil {
		u.setPhase(PhaseBackingUp)
		if err := u.runSnapshot(ctx, snapshot, tag); err != nil {
			return err
		}
		// A deploy may have started during the dump. The snapshot has
		// released its own busy slot by now, so it cannot trip this.
		if reason := u.busyReason(ctx); reason != "" {
			return &BusyError{Reason: reason}
		}
	}

	// Discovery can change during the download or a long snapshot.
	if err := u.checker.State().InstallError(u.current, tag); err != nil {
		return err
	}

	// 6. From here on the host changes. A revert or restart unit left from an
	// earlier attempt would make systemd-run refuse the unit name; clearing
	// it waits until now, so an attempt refused above (busy, a failed
	// snapshot) leaves systemd as it found it.
	u.setPhase(PhaseInstalling)
	if err := u.runCmd(ctx, u.stopTimerCmd()); err != nil {
		return fmt.Errorf("clearing old update timers: %w", err)
	}

	// Keep a crash-looping new binary restarting until the timer fires.
	changed, err := writeDropIn(u.unitDir, u.unit)
	if err != nil {
		return fmt.Errorf("writing the systemd drop-in: %w", err)
	}
	if changed {
		if err := u.runCmd(ctx, "systemctl daemon-reload"); err != nil {
			return fmt.Errorf("reloading systemd: %w", err)
		}
	}

	// 7. The dead-man switch. Counted as armed from the attempt on: a
	// runner that timed out may still have created the unit.
	timerArmed = true
	if err := u.runCmd(ctx, u.armTimerCmd()); err != nil {
		return fmt.Errorf("arming the revert timer: %w", err)
	}

	// 8. The marker goes down before the swap: should this process die right
	// after the rename, systemd starts the new binary, which finds the marker
	// and confirms itself instead of being reverted.
	markerWritten = true
	if err := writeJSONMarker(pending, pendingMarker{
		OperationID: u.Status().OperationID,
		From:        u.current,
		To:          tag,
		StartedAt:   u.Status().StartedAt.UTC().Format(time.RFC3339),
	}); err != nil {
		return fmt.Errorf("writing the pending marker: %w", err)
	}

	// 9. The swap. A hard link keeps the running inode as .prev with no
	// moment in which bin is missing, and no ETXTBSY from writing over it.
	if err := os.Remove(prev); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing the old %s: %w", prev, err)
	}
	if err := linkOrCopy(bin, prev); err != nil {
		return fmt.Errorf("keeping the running binary as %s: %w", prev, err)
	}
	prevLinked = true
	if err := os.Rename(tmp, bin); err != nil {
		return fmt.Errorf("installing the new binary: %w", err)
	}
	swapped = true
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("syncing %s: %w", dir, err)
	}

	// 10. Schedule the restart into the new binary from outside our cgroup
	// (see restartCmd); SIGTERM follows a couple of seconds later.
	u.setPhase(PhaseRestarting)
	if err := u.runCmd(ctx, u.restartCmd()); err != nil {
		return fmt.Errorf("scheduling the restart of %s: %w", u.unit, err)
	}
	slog.Info("self-update installed, restart scheduled", "from", u.current, "to", tag, "unit", u.unit)
	return nil
}

// runSnapshot runs the pre-update snapshot under snapshotTimeout. A
// *BusyError (another state backup holds the slot) comes back as is; every
// other failure is a *SnapshotError.
func (u *Updater) runSnapshot(ctx context.Context, snapshot SnapshotFunc, tag string) error {
	sctx, cancel := context.WithTimeout(ctx, u.snapshotTimeout)
	defer cancel()
	took, err := snapshot(sctx, u.current, tag)
	if err != nil {
		var busy *BusyError
		if errors.As(err, &busy) {
			return busy
		}
		return &SnapshotError{Err: err}
	}
	if took {
		slog.Info("self-update: state snapshot taken", "from", u.current, "to", tag)
	} else {
		slog.Info("self-update: no state snapshot (state backup not configured or paused)", "from", u.current, "to", tag)
	}
	return nil
}

// rollback is the Rollback job: swap bin and .prev, leave a marker for the
// next process, restart. A failure puts both names back where they were.
func (u *Updater) rollback(ctx context.Context, previous prevVersionCache) (err error) {
	version := previous.version
	bin := u.binPath
	prev := bin + prevSuffix
	tmp := filepath.Join(filepath.Dir(bin), ".krill-rollback.tmp")
	marker := u.markerPath(rolledbackMarkerName)

	stage := 0
	markerWritten, restartRequested := false, false
	defer func() {
		if err == nil {
			return
		}
		if restartRequested {
			// Nothing should be scheduled after an error, but a runner that
			// timed out may still have created the unit: cancel it before
			// the binaries move back.
			cctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
			defer cancel()
			if serr := u.runCmd(cctx, u.stopTimerCmd()); serr != nil {
				slog.Error("self-update: cancelling the restart timer failed", "unit", u.restartUnit, "detail", FailureDetail(serr))
			}
		}
		undoSwap(bin, prev, tmp, stage)
		if markerWritten {
			removeFile(marker)
		}
	}()

	// A restart unit left from an earlier attempt would make systemd-run
	// refuse the unit name.
	if err := u.runCmd(ctx, u.stopTimerCmd()); err != nil {
		return fmt.Errorf("clearing old update timers: %w", err)
	}
	// Work may have started since Rollback checked; the swap is the first
	// change, so this is the last moment to back out cleanly.
	if reason := u.busyReason(ctx); reason != "" {
		return &BusyError{Reason: reason}
	}
	fi, err := os.Lstat(prev)
	if err != nil || !previous.matches(fi) {
		return ErrTargetChanged
	}
	stage, err = swapWithPrev(bin, prev, tmp)
	if err != nil {
		return fmt.Errorf("swapping in the previous binary: %w", err)
	}
	fi, err = os.Lstat(bin)
	if err != nil || !previous.matches(fi) {
		// Unlike a pre-swap rejection, compensation may fail; no definitive receipt.
		return errSwapUnverified
	}
	markerWritten = true
	if err := writeJSONMarker(marker, rolledbackMarker{OperationID: u.Status().OperationID, From: u.current, To: version}); err != nil {
		return fmt.Errorf("writing the rollback marker: %w", err)
	}
	u.setPhase(PhaseRestarting)
	restartRequested = true
	if err := u.runCmd(ctx, u.restartCmd()); err != nil {
		return fmt.Errorf("scheduling the restart of %s: %w", u.unit, err)
	}
	// systemd-run acknowledges the timer, not the later restart. Bound only
	// the running receipt; the job slot and marker still prevent a second swap.
	u.mu.Lock()
	u.status.restartDeadline = u.now().Add(30 * time.Second)
	u.mu.Unlock()
	slog.Info("self-update rollback installed, restart scheduled", "from", u.current, "to", version, "unit", u.unit)
	return nil
}

var (
	errAssetMissing     = errors.New("release asset not found")
	errChecksumMismatch = errors.New("checksum mismatch")
	errSmokeTest        = errors.New("candidate verification failed")
	errSwapUnverified   = errors.New("cannot verify swapped rollback binary")
)

// FailureDetail is safe for logs even when the cause includes a redirect URL,
// a command or untrusted output from a candidate binary.
func FailureDetail(err error) string {
	switch {
	case errors.Is(err, errChecksumMismatch):
		return "checksum_mismatch"
	case errors.Is(err, errSmokeTest):
		return "smoke_test"
	case errors.Is(err, errSwapUnverified):
		return "swap_unverified"
	case errors.Is(err, ErrNoRelease):
		return "no_release"
	case errors.Is(err, errAssetMissing):
		return "asset_missing"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, fs.ErrPermission):
		return "permission_denied"
	default:
		return FailureReason(err)
	}
}

// get performs a GET that must answer 200. Errors name the requested file,
// not the URL a redirect led to.
func (a releaseAssets) get(ctx context.Context, name string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.baseURL+name, nil)
	if err != nil {
		return nil, fmt.Errorf("building the request for %s: %w", name, err)
	}
	req.Header.Set("User-Agent", fmt.Sprintf("krill/%s (%s/%s)", a.current, runtime.GOOS, runtime.GOARCH))
	resp, err := a.client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return nil, fmt.Errorf("downloading %s: %w", name, err)
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBodyDrain))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound && resp.Request.Response == nil {
			return nil, fmt.Errorf("downloading %s: status 404: %w", name, errAssetMissing)
		}
		return nil, fmt.Errorf("downloading %s: unexpected status %d", name, resp.StatusCode)
	}
	return resp, nil
}

// download streams the release asset into tmp and returns its sha256.
func (u *Updater) download(ctx context.Context, assets releaseAssets, asset, tmp string) (string, error) {
	resp, err := assets.get(ctx, asset)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.ContentLength > maxAssetBytes {
		return "", fmt.Errorf("%s is too large: %d bytes", asset, resp.ContentLength)
	}
	if resp.ContentLength > 0 {
		dir := filepath.Dir(tmp)
		free, err := u.freeBytes(dir)
		if err != nil {
			return "", fmt.Errorf("checking free space in %s: %w", dir, err)
		}
		if need := uint64(resp.ContentLength) + freeSpaceMargin; free < need {
			return "", fmt.Errorf("not enough free space in %s: %d bytes needed, %d available", dir, need, free)
		}
	}
	sum, err := streamToFile(resp.Body, tmp, maxAssetBytes)
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", asset, err)
	}
	return sum, nil
}

// streamToFile writes at most limit bytes from r into a new file at path
// (which must not exist), fsyncs it and returns the content's sha256. On
// error the caller removes whatever was written.
func streamToFile(r io.Reader, path string, limit int64) (string, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(r, limit+1))
	if err == nil && n > limit {
		err = fmt.Errorf("too large: over %d bytes", limit)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// smokeTest runs the staged binary's --version and insists on "krill <tag>".
// It catches a binary for another architecture, one that does not start at
// all, and an intact binary of the wrong release.
func (u *Updater) smokeTest(ctx context.Context, path, tag string) error {
	out, err := u.execVersion(ctx, path)
	if err != nil {
		return fmt.Errorf("smoke test: the new binary did not run: %w (output %q)", err, truncate(strings.TrimSpace(out), 200))
	}
	if want := "krill " + tag; firstLine(out) != want {
		return fmt.Errorf("smoke test: the new binary printed %q, want %q", truncate(strings.TrimSpace(out), 200), want)
	}
	return nil
}

// runVersion is the default smoke test: run `<path> --version` with an empty
// environment (the candidate binary must never see the DSN or passwords this
// process holds), from "/", with a 10s deadline and at most 4 KiB of output
// kept.
func runVersion(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Env = []string{}
	cmd.Dir = "/"
	out := &boundedBuffer{max: 4 << 10}
	cmd.Stdout = out
	cmd.Stderr = out
	// A child that forks a grandchild holding the output pipe must not keep
	// the smoke test blocked past its deadline.
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	return string(out.buf), err
}

// boundedBuffer keeps the first max bytes written to it and silently drops
// the rest (still reporting a full write, so the child never sees EPIPE).
type boundedBuffer struct {
	buf []byte
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.max - len(b.buf); room > 0 {
		b.buf = append(b.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}
