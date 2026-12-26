package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/traefik"
)

type LinkIngressReport struct {
	Role   string               `json:"role"`
	Relay  *IngressRelayReport  `json:"relay,omitempty"`
	Client *IngressClientReport `json:"client,omitempty"`
}

type IngressRelayReport struct {
	ReservationsState string                          `json:"reservations_state"`
	Reservations      []link.IngressReservationStatus `json:"reservations"`
	Peers             []link.IngressPeer              `json:"peers"`
}

type IngressClientReport struct {
	Domain          string              `json:"domain,omitempty"`
	GatewayPhase    string              `json:"gateway_phase"`
	OwnershipSource string              `json:"ownership_source"`
	Confirmation    IngressConfirmation `json:"confirmation"`
	Admission       IngressAdmission    `json:"admission"`
}

type IngressConfirmation struct {
	Source     string     `json:"source"`
	Freshness  string     `json:"freshness"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
}

type IngressAdmission struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

type installedIngressReader func(task, generation string, proofStarted time.Time) traefik.InstalledIngressDiagnostic

func (s *Service) SetInstalledIngressDiagnostics(trial *traefik.InstalledIngressTrial, publisher *traefik.IngressSnapshotPublisher) {
	s.ingressRead = func(task, generation string, proofStarted time.Time) traefik.InstalledIngressDiagnostic {
		if trial == nil {
			return traefik.InstalledIngressDiagnostic{Phase: "unknown", Block: "journal_unavailable"}
		}
		return trial.Diagnostic(publisher, task, generation, proofStarted)
	}
}

func (s *Service) LinkIngressStatus(ctx context.Context, id Identity) (LinkIngressReport, error) {
	if err := s.requireLinkOperator(id); err != nil {
		return LinkIngressReport{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	role, reservations, peers, err := s.link.IngressReservationsSnapshot(ctx)
	if err != nil {
		slog.WarnContext(ctx, "cannot read Link ingress role and reservations")
		return LinkIngressReport{Role: "unknown"}, nil
	}
	out := LinkIngressReport{Role: role}
	switch role {
	case link.RoleRelay:
		out.Relay = &IngressRelayReport{ReservationsState: "known", Reservations: reservations, Peers: peers}
	case link.RoleClient:
		var client IngressClientReport
		if s.ingressRead == nil {
			journal := traefik.ReadInstalledIngressDiagnostic(traefik.InstalledIngressStateDir)
			client = ingressClientReport(journal, link.IngressAdmissionSnapshot{}, time.Now())
		} else {
			client = readClientIngressReport(s.ingressRead, s.link.IngressAdmissionSnapshot)
		}
		out.Client = &client
	}
	return out, nil
}

func readClientIngressReport(read installedIngressReader, observe func() link.IngressAdmissionSnapshot) IngressClientReport {
	live := observe()
	journal := read(live.Task, live.Generation, live.ProofStarted)
	if live.State == "open" && journal.Block == "" {
		current := observe()
		if !live.SameOpenAdmission(current) {
			journal.Block = "observation_changed"
			live = current
		}
	}
	return ingressClientReport(journal, live, time.Now())
}

func ingressClientReport(journal traefik.InstalledIngressDiagnostic, live link.IngressAdmissionSnapshot, now time.Time) IngressClientReport {
	out := IngressClientReport{
		Domain: journal.Domain, GatewayPhase: journal.Phase, OwnershipSource: "journal",
		Confirmation: IngressConfirmation{Source: "none", Freshness: "unknown"},
		Admission:    IngressAdmission{State: "unknown", Reason: journal.Block},
	}
	switch journal.Phase {
	case "legacy":
		out.OwnershipSource = "stock_runtime"
	case "unknown":
		out.OwnershipSource = "none"
	case "confirmed":
		out.Confirmation.Source = "journal"
	}
	switch journal.Block {
	case "gateway_not_owned", "awaiting_confirmation", "trial_expired", "return_in_progress", "proof_lost":
		out.Admission.State = "closed"
	case "drain_pending", "target_unavailable", "target_unverified":
		if live.State == "closed" {
			out.Admission = IngressAdmission{State: live.State, Reason: live.Reason}
		}
	case "", "runtime_unavailable", "snapshot_unavailable", "observation_in_progress", "observation_changed":
		if live.State == "closed" || live.State == "unknown" && live.Reason != "runtime_unavailable" {
			out.Admission = IngressAdmission{State: live.State, Reason: live.Reason}
		}
		if journal.Block == "" {
			observed := live.ObservedAt.UTC()
			out.Confirmation = IngressConfirmation{Source: "live_link", Freshness: "unknown", ObservedAt: &observed}
			if !now.Before(journal.ProofUntil) || !now.Before(live.FreshUntil) {
				out.Admission = IngressAdmission{State: "unknown", Reason: "proof_stale"}
			} else if !journal.ProofCurrent(now) {
				out.Admission = IngressAdmission{State: "unknown", Reason: "observation_changed"}
			} else {
				out.Confirmation.Freshness = "fresh"
				out.Admission = IngressAdmission{State: live.State, Reason: live.Reason}
			}
		}
	}
	return out
}
