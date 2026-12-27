package selfupdate

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestRevertClaimExcludesConfirmationAndManualRollback(t *testing.T) {
	h := newHarness(t)
	if _, _, err := h.u.StartOperation(t.Context(), updateID, "install", testTag, testAdmission); err != nil {
		t.Fatal(err)
	}
	h.u.wg.Wait()
	candidate := nextProcess(t, h, testTag)
	candidate.confirmWait = 30 * time.Millisecond
	candidate.execVersion = func(context.Context, string) (string, error) { return "krill " + testCurrent, nil }
	// Pause the actual timer script after it has claimed pending, before replacing bin.
	dir := t.TempDir()
	shim := `mv() { if [ "$2" = ` + shellQuote(h.prev) + ` ]; then echo claimed; read -r resume || exit 1; fi; command mv "$@"; }; `
	ctl := "systemctl() { ( exec 8>>" + shellQuote(filepath.Join(h.runDir, hostUpdateLock)) + "; flock -n 8 ); }; "
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-ec", shim+ctl+revertScript(h.bin, h.runDir, testUnit))
	cmd.Env = revertTestEnv(t, dir, "flock", "mv")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = in.Close()
			_ = cmd.Wait()
		}
	}()
	var b [8]byte
	if _, err := out.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	if lock, err := lockHostUpdates(h.runDir); err == nil {
		lock.Close()
		t.Error("timer exposed the binary swap to another host writer")
	}
	candidate.ConfirmStartup(t.Context())
	if _, ok := candidate.LastResult(); ok {
		t.Error("candidate reported its own revert")
	}
	if !markerExists(candidate.markerPath(revertingMarkerName)) {
		t.Error("lost claimed marker")
	}
	if err := candidate.Rollback(); !errors.Is(err, ErrJobRunning) && !errors.Is(err, ErrPending) {
		t.Errorf("concurrent rollback: %v", err)
	}
	candidate.wg.Wait()
	if _, err := in.Write([]byte("resume\n")); err != nil {
		t.Fatal(err)
	}
	_ = in.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	assertContent(t, h.bin, oldContent)
	candidate.ConfirmStartup(t.Context())
	if _, ok := candidate.LastResult(); ok {
		t.Error("candidate consumed marker before restored startup")
	}
	restored := nextProcess(t, h, testCurrent)
	restored.ConfirmStartup(t.Context())
	op, err := restored.Operation(updateID)
	if err != nil || op.Status != "reverted" {
		t.Fatalf("restored receipt: %+v %v", op, err)
	}
	assertLast(t, restored, Result{From: testCurrent, To: testTag, Reason: "reverted"})
}

func TestOperationCancellation(t *testing.T) {
	for _, step := range []string{"queue", "busy", "previous", "reservation"} {
		t.Run(step, func(t *testing.T) {
			h := newHarness(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			probe := func(c context.Context) {
				close(entered)
				select {
				case <-release:
				case <-c.Done():
				}
			}
			action, tag := "install", testTag
			switch step {
			case "queue":
				h.u.admission <- struct{}{}
				close(entered)
			case "busy":
				h.u.busy = func(c context.Context) string { probe(c); return "" }
			case "previous":
				action, tag = "rollback", "v0.0.9"
				writeFile(t, h.prev, prevContent)
				h.u.execVersion = func(c context.Context, _ string) (string, error) { probe(c); return "", c.Err() }
			}
			done := make(chan error, 1)
			go func() {
				_, _, err := h.u.StartOperation(ctx, updateID, action, tag, func(save func() error) error {
					if step == "reservation" {
						probe(ctx)
					}
					return save()
				})
				done <- err
			}()
			<-entered
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("cancellation: %v", err)
				}
				if step == "queue" {
					<-h.u.admission
				}
			case <-time.After(time.Second):
				t.Error("request still blocked after cancellation")
				if step == "queue" {
					<-h.u.admission
				}
				unblock()
				<-done
			}
			h.u.wg.Wait()
			if _, err := h.u.Operation(updateID); !errors.Is(err, ErrOperationMissing) {
				t.Errorf("reserved cancelled request: %v", err)
			}
			h.assertNoTimer(t)
		})
	}
}

func TestOperationCommitBoundary(t *testing.T) {
	for _, lostCommit := range []bool{false, true} {
		h := newHarness(t)
		ctx, cancel := context.WithCancel(t.Context())
		commitErr := errors.New("commit not acknowledged")
		_, started, err := h.u.StartOperation(ctx, updateID, "install", testTag, func(save func() error) error {
			if err := save(); err != nil {
				return err
			}
			cancel()
			if lostCommit {
				return commitErr
			}
			return nil
		})
		cancel()
		h.u.wg.Wait()
		if lostCommit {
			if started || !errors.Is(err, commitErr) {
				t.Fatalf("launched on ambiguous commit: %v %v", started, err)
			}
			h.assertNoTimer(t)
			op, launched, err := h.u.StartOperation(t.Context(), updateID, "install", testTag, testAdmission)
			if err != nil || launched || op.Status != "unknown" {
				t.Fatalf("ambiguous reservation reused: %+v %v", op, err)
			}
		} else if err != nil || !started || h.u.Status().Phase != PhaseRestarting {
			t.Fatalf("lost accepted job on disconnect: %v %v", h.u.Status(), err)
		}
	}
}

func TestCandidateDoesNotConsumeLegacyRevert(t *testing.T) {
	h := newHarness(t)
	path := h.u.markerPath(revertedMarkerName)
	writeFile(t, path, testTag+"\n")
	candidate := nextProcess(t, h, testTag)
	candidate.ConfirmStartup(t.Context())
	if _, ok := candidate.LastResult(); ok {
		t.Fatal("candidate reported its own return")
	}
	assertContent(t, path, testTag+"\n")
	h.u.ConfirmStartup(t.Context())
	assertLast(t, h.u, Result{From: testCurrent, To: testTag, Reason: "reverted"})
}

func TestConfirmationReleasesHostLockBeforeStop(t *testing.T) {
	h := newHarness(t)
	h.u.current = testTag
	writePending(t, h, testCurrent, testTag)
	h.runner.onRun = func(string) {
		lock, err := lockHostUpdates(h.runDir)
		if err != nil {
			t.Errorf("systemctl stop under host lock: %v", err)
			return
		}
		lock.Close()
	}
	h.u.ConfirmStartup(t.Context())
	assertCmds(t, h.runner.cmds(), stopTimerCmd)
}

func TestPreviousRejectsSymlink(t *testing.T) {
	h := newHarness(t)
	h.prevOut = "krill v0.0.9"
	writeFile(t, h.prev, prevContent)
	if _, ok := h.u.Previous(t.Context()); !ok {
		t.Fatal("missing real previous file")
	}
	if err := os.Rename(h.prev, h.prev+".target"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(h.prev+".target", h.prev); err != nil {
		t.Fatal(err)
	}
	if tag, ok := h.u.Previous(t.Context()); ok {
		t.Errorf("ineligible rollback advertised: %s", tag)
	}
	if err := h.u.Rollback(); !errors.Is(err, ErrNoPrevious) {
		t.Fatal(err)
	}
}

func TestUpdateCheckLogDoesNotEchoRedirect(t *testing.T) {
	c, srv := newTestChecker(redirectTo(302, "/owner/repo/releases/tag/private-fixture"))
	defer srv.Close()
	var buf bytes.Buffer
	old := slog.Default()
	defer slog.SetDefault(old)
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	c.runAndLog(t.Context())
	if c.State().Err == nil || !strings.Contains(buf.String(), "update check failed") || strings.Contains(buf.String(), "private-fixture") {
		t.Error("missing diagnostic or leaked release redirect")
	}
}

func TestOperationFailureLog(t *testing.T) {
	for _, step := range []string{"checksum_mismatch", "smoke_test"} {
		t.Run(step, func(t *testing.T) {
			h := newHarness(t)
			if step == "checksum_mismatch" {
				h.asset = []byte("bad checksum")
			} else {
				h.stagedOut = "https://example.test/private-fixture"
			}
			var buf bytes.Buffer
			old := slog.Default()
			defer slog.SetDefault(old)
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			if _, _, err := h.u.StartOperation(t.Context(), updateID, "install", testTag, testAdmission); err != nil {
				t.Fatal(err)
			}
			h.u.wg.Wait()
			_, failure, found := strings.Cut(buf.String(), "self-update failed")
			if !found || !strings.Contains(failure, "operation_id="+updateID) || !strings.Contains(failure, "detail="+step) || strings.Contains(buf.String(), "private-fixture") {
				t.Error("missing safe operation diagnostic or leaked smoke output")
			}
			if op, err := h.u.Operation(updateID); err != nil || op.Reason != "update_failed" {
				t.Fatalf("receipt: %+v %v", op, err)
			}
		})
	}
}

func TestOperationPostSwapUncertain(t *testing.T) {
	h := newHarness(t)
	writeFile(t, h.prev, prevContent)
	h.prevOut = "krill v0.0.9"
	original := linkFile
	defer func() { linkFile = original }()
	// Replace .prev after preflight, then make the compensating swap fail.
	linkFile = func(src, dst string) error {
		if !strings.HasSuffix(dst, ".krill-rollback.tmp") {
			return original(src, dst)
		}
		if data, _ := os.ReadFile(src); string(data) != "old-binary" {
			return syscall.EIO
		}
		if err := os.WriteFile(h.prev, []byte("unexpected-target"), 0755); err != nil {
			return err
		}
		return original(src, dst)
	}
	if _, _, err := h.u.StartOperation(t.Context(), updateID, "rollback", "v0.0.9", testAdmission); err != nil {
		t.Fatal(err)
	}
	h.u.wg.Wait()
	assertContent(t, h.bin, "unexpected-target")
	h.assertNoTimer(t)
	op, err := nextProcess(t, h, testCurrent).Operation(updateID)
	if err != nil || op.Status != "unknown" {
		t.Fatalf("post-swap result: %+v %v", op, err)
	}
}
