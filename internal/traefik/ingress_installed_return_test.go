package traefik

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestInstalledIngressReturnIntentSurvivesOldTrial(t *testing.T) {
	trial, record, reopen, _ := installedConfirmationFixture(t)
	record.Installed.OperationID = "operation"
	if err := trial.trial.save(record); err != nil {
		t.Fatal(err)
	}
	view, err := trial.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	held := false
	fence := func(id, epoch string) bool { return id == "operation" && epoch == "live" && held }
	trial.SetReturnFence(fence)
	check := func(tr *InstalledIngressTrial, allow bool) {
		t.Helper()
		tr.SetReturnFence(fence)
		_, err := tr.ValidateAppACME(t.Context(), record.Epoch, record.Address, record.Installed.Host)
		if (err == nil) != allow {
			t.Fatalf("admission allowed=%t: %v", allow, err)
		}
	}
	denied := errors.New("operator revoked")
	if err := trial.BeginReturn(t.Context(), view, func(context.Context, func() error) error { return denied }, func() error { t.Fatal("saved unauthorized veto"); return nil }); !errors.Is(err, denied) {
		t.Fatal(err)
	}
	check(reopen(), true)
	allow := func(_ context.Context, save func() error) error { return save() }
	fault := errors.New("intent sync failed")
	if err := trial.BeginReturn(t.Context(), view, allow, func() error { return fault }); !errors.Is(err, fault) {
		t.Fatal(err)
	}
	if v, err := trial.View(t.Context()); err != nil || v.Draining {
		t.Fatalf("premature drain: %v", err)
	}
	check(reopen(), true)
	// Take the journal directory offline after the veto commits, then recover
	// the older clean record as after a lost directory sync.
	dir := trial.trial.dir
	old := filepath.Join(filepath.Dir(dir), "previous")
	err = trial.BeginReturn(t.Context(), view, allow, func() error {
		held = true
		return os.Rename(dir, old)
	})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected a failed drain save, got %v", err)
	}
	if err := os.Rename(old, dir); err != nil {
		t.Fatal(err)
	}
	check(reopen(), false)
}

func TestInstalledIngressUnrestorableTargetStaysClosed(t *testing.T) {
	tr, r, reopen, _ := installedConfirmationFixture(t)
	r.Installed.OperationID = "op"
	if err := tr.trial.save(r); err != nil {
		t.Fatal(err)
	}
	if err := tr.FenceUnavailableApp(t.Context(), "stale", "op"); err == nil {
		t.Fatal("stale owner fenced active app")
	}
	if err := tr.FenceUnavailableApp(t.Context(), r.Epoch, "op"); err != nil {
		t.Fatal(err)
	}
	fresh := reopen()
	fresh.SetReturnFence(func(string, string) bool { return false })
	if _, err := fresh.ValidateAppACME(t.Context(), r.Epoch, r.Address, r.Installed.Host); !errors.Is(err, errAppProofLost) {
		t.Fatalf("reopened admission: %v", err)
	}
	v, err := fresh.View(t.Context())
	if err != nil || v.Draining || v.Released || v.Phase != InstalledIngressConfirmed {
		t.Fatalf("changed owner: %v", err)
	}
}

func TestInstalledIngressReturnRefusesUnknownGateway(t *testing.T) {
	trial, record, _, _ := installedConfirmationFixture(t)
	record.Installed.OperationID = "operation"
	record.Candidate.Name = "different-gateway"
	if err := trial.trial.save(record); err != nil {
		t.Fatal(err)
	}
	view, err := trial.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	err = trial.BeginReturn(t.Context(), view, nil, func() error {
		t.Fatal("recorded return before verifying gateway ownership")
		return nil
	})
	if !errors.Is(err, errTrialChanged) {
		t.Fatal(err)
	}
}
