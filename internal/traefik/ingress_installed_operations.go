package traefik

import (
	"context"
	"reflect"
	"time"
)

// A pending phase alone only proves that a Swarm write was about to be attempted.
func (t *InstalledIngressTrial) RecordPending(ctx context.Context, epoch, task, generation string) error {
	return t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		i := r.Installed
		if i == nil || i.OperationID == "" || r.Epoch != epoch || r.Phase != ingressTrialPending || i.Draining || i.PendingTask != "" || task == "" || generation == "" || t.returnFenced(r) {
			return errTrialPhase
		}
		current, err := t.trial.candidate(ctx, r)
		if err != nil || current != task || !time.Now().Before(r.Deadline) || t.trial.checkActor(epoch) != nil {
			return errTrialChanged
		}
		i.PendingTask, i.PendingGeneration = task, generation
		return t.trial.save(r)
	})
}

// FenceUnavailableApp keeps a later restart from treating a transient loss of
// the sealed replica as a fresh confirmation. It does not initiate return.
func (t *InstalledIngressTrial) FenceUnavailableApp(ctx context.Context, epoch, operation string) error {
	return t.trial.txn(ctx, func(_ context.Context, r *ingressTrialRecord) error {
		i := r.Installed
		if r.Epoch != epoch || r.Phase != ingressTrialConfirmed || i == nil || i.App == nil || operation == "" || i.OperationID != operation || i.Draining || i.Handoff != "" || i.Rotation != nil {
			return errTrialPhase
		}
		if i.GatewayProofLost {
			return nil
		}
		i.GatewayProofLost = true
		return t.trial.save(r)
	})
}

// Persist the independent veto before the first possibly ambiguous trial save.
// The operator lock excludes a handoff while the transition lock excludes admission.
func (t *InstalledIngressTrial) BeginReturn(ctx context.Context, v InstalledIngressView, commit IngressCommit, persist func() error) error {
	return t.trial.txn(ctx, func(ctx context.Context, r *ingressTrialRecord) error {
		i := r.Installed
		if i == nil || i.App == nil || i.OperationID == "" || i.OperationID != v.Plan.OperationID || r.Epoch != v.Epoch || i.Released || i.Handoff != "" || i.Rotation != nil {
			return errTrialPhase
		}
		s, err := t.trial.current(ctx, r)
		if err != nil {
			return err
		}
		// Only restore knows the intermediate staged spec after quiescence.
		if r.Phase != ingressTrialReturning && !installedReturnedSpec(s, r) && !reflect.DeepEqual(s.Spec, r.Candidate) {
			return errTrialChanged
		}
		if commit == nil {
			return errTrialPhase
		}
		return commit(ctx, func() error {
			if err := persist(); err != nil {
				return err
			}
			i.Draining = true
			return t.trial.save(r)
		})
	})
}
