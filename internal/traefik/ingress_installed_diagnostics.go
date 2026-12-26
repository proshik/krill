package traefik

import (
	"crypto/cipher"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	guard "github.com/proshik/krill/internal/traefik/ingressguard"
)

const ingressDiagnosticJournalLimit = 8 << 20

type installedDiagnosticTarget struct {
	epoch            string
	identity         guard.Target
	published, until time.Time
}

func openIngressRegular(path string) (*os.File, os.FileInfo, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, errors.New("cannot open a regular ingress state file")
	}
	return f, info, nil
}

func readIngressDiagnosticRecord(dir string, key cipher.AEAD) (ingressTrialRecord, error) {
	f, info, err := openIngressRegular(filepath.Join(dir, "trial"))
	if err != nil {
		return ingressTrialRecord{}, err
	}
	defer f.Close()
	if info.Size() > ingressDiagnosticJournalLimit {
		return ingressTrialRecord{}, errors.New("ingress journal exceeds the diagnostic limit")
	}
	sealed, err := io.ReadAll(io.LimitReader(f, ingressDiagnosticJournalLimit+1))
	if err != nil {
		return ingressTrialRecord{}, err
	}
	if len(sealed) > ingressDiagnosticJournalLimit {
		return ingressTrialRecord{}, errors.New("ingress journal exceeds the diagnostic limit")
	}
	return decodeIngressTrialRecord(sealed, key)
}

type InstalledIngressDiagnostic struct {
	Domain, Phase, Block string
	ProofUntil           time.Time
	proofCurrent         func(time.Time) bool
}

func (d InstalledIngressDiagnostic) ProofCurrent(now time.Time) bool {
	return now.Before(d.ProofUntil) && (d.proofCurrent == nil || d.proofCurrent(now))
}

func ReadInstalledIngressDiagnostic(dir string) InstalledIngressDiagnostic {
	unknown := InstalledIngressDiagnostic{Phase: "unknown", Block: "journal_unavailable"}
	legacy := InstalledIngressDiagnostic{Phase: "legacy", Block: "gateway_not_owned"}
	if err := checkInstalledIngressDir(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return legacy
		}
		return unknown
	}
	if _, err := os.Lstat(filepath.Join(dir, "trial")); errors.Is(err, os.ErrNotExist) {
		return legacy
	} else if err != nil {
		return unknown
	}
	key, err := readInstalledIngressKey(filepath.Join(dir, "key"))
	if err != nil || key == ([32]byte{}) {
		return unknown
	}
	seal, err := ingressTrialCipher(key)
	if err != nil {
		return unknown
	}
	r, err := readIngressDiagnosticRecord(dir, seal)
	if err != nil {
		return unknown
	}
	return installedIngressDiagnostic(&r)
}

func (t *InstalledIngressTrial) Diagnostic(p *IngressSnapshotPublisher, task, generation string, proofStarted time.Time) InstalledIngressDiagnostic {
	// The journal is atomically replaced. A read without the transition lock
	// can report its phase but cannot combine it with in-process proof state.
	lock, _, err := openIngressRegular(filepath.Join(t.trial.dir, "transition.lock"))
	locked := false
	if err == nil {
		defer lock.Close()
		locked = unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB) == nil
	}
	r, err := readIngressDiagnosticRecord(t.trial.dir, t.trial.key)
	if err != nil {
		return InstalledIngressDiagnostic{Phase: "unknown", Block: "journal_unavailable"}
	}
	out := installedIngressDiagnostic(&r)
	if out.Block != "runtime_unavailable" {
		return out
	}
	if !locked {
		out.Block = "observation_in_progress"
		return out
	}
	if t.checkAppAdmission(&r) != nil {
		out.Block = "proof_lost"
		return out
	}
	if deploy := r.Installed.Deploy; deploy != nil && (deploy.Phase == InstalledSerialStopOld || deploy.Phase == InstalledSerialStopNew) {
		out.Block = "drain_pending"
		return out
	}
	if p == nil {
		return out
	}
	out.Block = "snapshot_unavailable"
	if ready := p.ready.Load(); ready != nil && time.Now().Before(ready.until) && ready.generation == generation &&
		t.admittedEpoch == r.Epoch && t.admittedGeneration == generation && r.Installed.GatewayTask == task && task != "" {
		target := t.diagnosticTarget.Load()
		switch {
		case target == nil || target.epoch != r.Epoch || !time.Now().Before(target.until):
			out.Block = "target_unavailable"
		case !proofStarted.After(target.published):
			out.Block = "target_unverified"
		default:
			out.ProofUntil, out.Block = ready.until, ""
			if target.until.Before(out.ProofUntil) {
				out.ProofUntil = target.until
			}
			out.proofCurrent = func(now time.Time) bool {
				current := t.diagnosticTarget.Load()
				snapshot := p.ready.Load()
				return current != nil && current.epoch == target.epoch && current.published == target.published && now.Before(current.until) &&
					snapshot != nil && snapshot.generation == generation && now.Before(snapshot.until)
			}
		}
	}
	return out
}

func installedIngressDiagnostic(r *ingressTrialRecord) InstalledIngressDiagnostic {
	v, err := installedView(r)
	if err != nil || v.Epoch == "" || v.Plan.Host == "" {
		return InstalledIngressDiagnostic{Phase: "unknown", Block: "journal_unavailable"}
	}
	out := InstalledIngressDiagnostic{Domain: v.Plan.Host, Phase: v.Phase}
	switch {
	case v.Released:
		out.Block = "gateway_not_owned"
	case v.Draining || v.Phase == ingressTrialReturning || v.Phase == ingressTrialReturned:
		out.Phase, out.Block = "returning", "return_in_progress"
	case v.Phase == ingressTrialConfirmed:
		if r.Installed.GatewayProofLost || r.Installed.GatewayTask == "" {
			out.Block = "proof_lost"
		} else {
			out.Block = "runtime_unavailable"
		}
	case v.Phase == ingressTrialPending && !time.Now().Before(v.Due):
		out.Block = "trial_expired"
	default:
		out.Block = "awaiting_confirmation"
	}
	return out
}
