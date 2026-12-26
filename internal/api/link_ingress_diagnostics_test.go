package api

import (
	"testing"
	"time"

	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/traefik"
)

func TestIngressReportRechecksSessionAfterReadingJournal(t *testing.T) {
	now := time.Now()
	live := link.IngressAdmissionSnapshot{State: "open", Reason: "confirmed", Task: "gateway", Generation: "route", ProofStarted: now, ObservedAt: now, FreshUntil: now.Add(time.Minute)}
	out := readClientIngressReport(func(task, gen string, started time.Time) traefik.InstalledIngressDiagnostic {
		if task != "gateway" || gen != "route" || started != now {
			t.Fatalf("proof was not bound to the sampled task and generation: %s/%s", task, gen)
		}
		live = link.IngressAdmissionSnapshot{State: "closed", Reason: "session_disconnected"}
		return traefik.InstalledIngressDiagnostic{Phase: "confirmed", ProofUntil: now.Add(time.Minute)}
	}, func() link.IngressAdmissionSnapshot { return live })
	if out.GatewayPhase != "confirmed" || out.Admission.State != "closed" || out.Admission.Reason != "session_disconnected" || out.Confirmation.Freshness != "unknown" {
		t.Fatalf("lost session was still reported as live: %+v", out)
	}
}

func TestIngressClientReportRequiresBothFreshnessWindows(t *testing.T) {
	now := time.Now()
	live := link.IngressAdmissionSnapshot{State: "open", Reason: "confirmed", ObservedAt: now.Add(-time.Second), FreshUntil: now.Add(time.Second)}
	journal := traefik.InstalledIngressDiagnostic{Domain: "app.example.test", Phase: "confirmed", ProofUntil: now.Add(time.Second)}
	for _, tc := range []struct {
		name, state, freshness, reason string
		change                         func(*traefik.InstalledIngressDiagnostic, *link.IngressAdmissionSnapshot)
	}{
		{"verified", "open", "fresh", "confirmed", func(*traefik.InstalledIngressDiagnostic, *link.IngressAdmissionSnapshot) {}},
		{"expired witness", "unknown", "unknown", "proof_stale", func(_ *traefik.InstalledIngressDiagnostic, l *link.IngressAdmissionSnapshot) { l.FreshUntil = now }},
		{"expired publisher", "unknown", "unknown", "proof_stale", func(j *traefik.InstalledIngressDiagnostic, _ *link.IngressAdmissionSnapshot) { j.ProofUntil = now }},
		{"replaced publisher", "unknown", "unknown", "snapshot_unavailable", func(j *traefik.InstalledIngressDiagnostic, _ *link.IngressAdmissionSnapshot) {
			j.Block = "snapshot_unavailable"
		}},
		{"durable loss", "closed", "unknown", "proof_lost", func(j *traefik.InstalledIngressDiagnostic, _ *link.IngressAdmissionSnapshot) { j.Block = "proof_lost" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j, l := journal, live
			tc.change(&j, &l)
			out := ingressClientReport(j, l, now)
			if out.GatewayPhase != "confirmed" || out.Admission.State != tc.state || out.Admission.Reason != tc.reason || out.Confirmation.Freshness != tc.freshness {
				t.Fatalf("unexpected admission report: %+v", out)
			}
		})
	}
}
