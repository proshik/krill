package traefik

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestInstalledIngressDiagnosticReadsWithoutExtendingOwnership(t *testing.T) {
	trial, record, reopen, _ := installedConfirmationFixture(t)
	dir := trial.trial.dir
	if got := ReadInstalledIngressDiagnostic(dir); got.Phase != "confirmed" || got.Domain != "app.example.test" || got.Block != "runtime_unavailable" {
		t.Fatalf("stock reader claimed live admission for a confirmed journal: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "transition.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stock diagnostic created a lock: %v", err)
	}
	v, err := trial.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	pub := trial.AppPublisher(v, "", "")
	ready := &ingressSnapshot{generation: "live", until: time.Now().Add(time.Minute)}
	pub.ready.Store(ready)
	publishDiagnosticFixtureTarget(t, trial, v, 8443)
	started := time.Now()
	if err := trial.OpenAppAdmission(t.Context(), record.Epoch, "confirmed-task", "live", pub); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "trial")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := trial.Diagnostic(pub, "confirmed-task", "live", started); got.Phase != "confirmed" || got.Block != "" || got.ProofUntil.After(ready.until) || !got.ProofCurrent(time.Now()) {
			t.Fatalf("live proof not reported: %+v", got)
		}
	}
	if got := trial.Diagnostic(pub, "confirmed-task", "older", started); got.Block != "snapshot_unavailable" || !got.ProofUntil.IsZero() {
		t.Fatalf("mismatched generation reported as confirmed: %+v", got)
	}
	if got := reopen().Diagnostic(pub, "confirmed-task", "live", started); got.Block != "proof_lost" || got.Phase != "confirmed" || !got.ProofUntil.IsZero() {
		t.Fatalf("unclean restart inferred admission from the journal alone: %+v", got)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) || pub.ready.Load() != ready {
		t.Fatalf("diagnostic changed the journal or publisher snapshot: %v", err)
	}
}

func TestInstalledIngressDiagnosticDoesNotReuseOpenProofInSerialDrain(t *testing.T) {
	trial, record, _, _ := installedConfirmationFixture(t)
	v, err := trial.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	pub := trial.AppPublisher(v, "", "")
	pub.ready.Store(&ingressSnapshot{generation: "live", until: time.Now().Add(time.Minute)})
	if err := trial.OpenAppAdmission(t.Context(), record.Epoch, "confirmed-task", "live", pub); err != nil {
		t.Fatal(err)
	}
	if err := trial.trial.txn(t.Context(), func(_ context.Context, r *ingressTrialRecord) error {
		r.Installed.Handoff = "fixture"
		r.Installed.Deploy = &InstalledIngressDeploy{Name: "fixture", ID: 10, VolumeName: "fixture-data", Phase: InstalledSerialStopOld}
		return trial.trial.save(r)
	}); err != nil {
		t.Fatal(err)
	}
	if got := trial.Diagnostic(pub, "confirmed-task", "live", time.Now()); got.Phase != "confirmed" || got.Block != "drain_pending" || !got.ProofUntil.IsZero() {
		t.Fatalf("serial drain reused previously open proof: %+v", got)
	}
}

func TestInstalledIngressDiagnosticRequiresNewOrdinaryProofAfterRouteCloses(t *testing.T) {
	for _, phase := range []string{"volume-start", "volume-restore"} {
		t.Run(phase, func(t *testing.T) {
			trial, record, _, _ := installedConfirmationFixture(t)
			v, err := trial.View(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			pub := trial.AppPublisher(v, "", "")
			pub.ready.Store(&ingressSnapshot{generation: "live", until: time.Now().Add(time.Minute)})
			publishDiagnosticFixtureTarget(t, trial, v, 8443)
			oldProof := time.Now()
			if err := trial.OpenAppAdmission(t.Context(), record.Epoch, "confirmed-task", "live", pub); err != nil {
				t.Fatal(err)
			}
			if got := trial.Diagnostic(pub, "confirmed-task", "live", oldProof); got.Block != "" {
				t.Fatalf("old target not admitted: %+v", got)
			}
			publishDiagnosticFixtureTarget(t, trial, v, 8443)
			sample := trial.Diagnostic(pub, "confirmed-task", "live", oldProof)
			if sample.Block != "" || !sample.ProofCurrent(time.Now()) {
				t.Fatalf("lease renewal invalidated same target: %+v", sample)
			}
			if err := trial.CloseAppTarget(v); err != nil {
				t.Fatal(err)
			}
			if sample.ProofCurrent(time.Now()) {
				t.Fatal("closing the target left an earlier diagnostic sample current")
			}
			if err := trial.trial.txn(t.Context(), func(_ context.Context, r *ingressTrialRecord) error {
				r.Installed.Handoff = "fixture"
				r.Installed.Deploy = &InstalledIngressDeploy{Name: "fixture", ID: 10, VolumeName: "fixture-data", Phase: phase}
				return trial.trial.save(r)
			}); err != nil {
				t.Fatal(err)
			}
			if got := trial.Diagnostic(pub, "confirmed-task", "live", oldProof); got.Block != "target_unavailable" {
				t.Fatalf("closed target: %+v", got)
			}
			publishDiagnosticFixtureTarget(t, trial, v, 8443)
			if got := trial.Diagnostic(pub, "confirmed-task", "live", oldProof); got.Block != "target_unverified" {
				t.Fatalf("republication reused old proof: %+v", got)
			}
			if got := trial.Diagnostic(pub, "confirmed-task", "live", time.Now()); got.Block != "" {
				t.Fatalf("new ordinary proof rejected: %+v", got)
			}
		})
	}
}

func publishDiagnosticFixtureTarget(t *testing.T, trial *InstalledIngressTrial, v InstalledIngressView, port uint16) {
	t.Helper()
	backend := HTTPBackend{IP: netip.MustParseAddr("10.0.0.2"), TLS: &HTTPBackendTLS{Port: port, ServerName: "app.example.test", RootCA: "fixture-ca"}}
	if err := trial.WriteAppTarget(v, "active", backend, time.Now().Add(time.Minute), [32]byte{1}); err != nil {
		t.Fatal(err)
	}
}

func TestInstalledIngressDiagnosticRejectsOversizedOrSpecialFiles(t *testing.T) {
	trial, _, _, _ := installedConfirmationFixture(t)
	dir := trial.trial.dir
	path := filepath.Join(dir, "trial")
	if err := os.Truncate(path, 9<<20); err != nil {
		t.Fatal(err)
	}
	if _, err := readIngressDiagnosticRecord(dir, trial.trial.key); err == nil || err.Error() != "ingress journal exceeds the diagnostic limit" {
		t.Fatalf("expected size rejection before authentication, got %v", err)
	}
	if got := ReadInstalledIngressDiagnostic(dir); got.Block != "journal_unavailable" {
		t.Fatalf("oversize: %+v", got)
	}
	for _, name := range []string{"trial", "key", "transition.lock"} {
		t.Run(name, func(t *testing.T) {
			trial, _, _, _ := installedConfirmationFixture(t)
			if _, err := trial.View(t.Context()); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(trial.trial.dir, name)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := unix.Mkfifo(path, 0600); err != nil {
				t.Fatal(err)
			}
			got := make(chan InstalledIngressDiagnostic, 1)
			go func() {
				if name == "transition.lock" {
					got <- trial.Diagnostic(nil, "", "", time.Time{})
					return
				}
				got <- ReadInstalledIngressDiagnostic(trial.trial.dir)
			}()
			select {
			case result := <-got:
				if result.Block != "journal_unavailable" && !(name == "transition.lock" && result.Block == "observation_in_progress") {
					t.Fatalf("FIFO: %+v", result)
				}
			case <-time.After(time.Second):
				t.Fatal("diagnostic blocked on FIFO")
			}
		})
	}
}

func TestInstalledIngressDiagnosticDistinguishesMissingAndInvalidJournal(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-created")
	if got := ReadInstalledIngressDiagnostic(dir); got.Phase != "legacy" || got.Block != "gateway_not_owned" {
		t.Fatalf("absent journal: %+v", got)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read created its state directory: %v", err)
	}
	trial, _, _, _ := installedConfirmationFixture(t)
	if err := os.WriteFile(filepath.Join(trial.trial.dir, "trial"), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := ReadInstalledIngressDiagnostic(trial.trial.dir); got.Phase != "unknown" || got.Block != "journal_unavailable" {
		t.Fatalf("invalid journal: %+v", got)
	}
}
