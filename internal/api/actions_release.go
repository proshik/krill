package api

import (
	"context"
	"errors"
	"fmt"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
)

const (
	CodeNothingToApply        Code = "nothing_to_apply"
	CodeApplyTargetMoved      Code = "apply_target_moved"
	CodeApplyNeedsDeploy      Code = "apply_needs_deploy"
	CodeAppStopped            Code = "app_stopped"
	CodeDeploymentHeadChanged Code = "deployment_head_changed"
	CodeReleaseUnavailable    Code = "release_unavailable"
	CodeReleaseDrift          Code = "release_drift"
	CodeIngressLocked         Code = "ingress_locked"
)

type ApplySettingsInput struct {
	ExpectedLatestDeploymentID *int64 `json:"expected_latest_deployment_id" jsonschema:"ID of the newest deployment attempt in history (including errors), or 0 for empty history; keep the same value on retry"`
}

type RollbackInput struct {
	ApplySettingsInput
	SourceDeploymentID int64 `json:"source_deployment_id" jsonschema:"exact ID of a confirmed historical deployment of this application"`
}

type RollbackAccepted struct {
	DeployAccepted
	SourceDeploymentID int64  `json:"source_deployment_id"`
	Scope              string `json:"scope"`
}

func releaseActionError(op string, err error) error {
	for _, refusal := range []struct {
		err  error
		code Code
	}{
		{deploy.ErrNothingToApply, CodeNothingToApply},
		{deploy.ErrApplyTargetMoved, CodeApplyTargetMoved},
		{deploy.ErrApplyNeedsDeploy, CodeApplyNeedsDeploy},
		{deploy.ErrApplyStopped, CodeAppStopped},
		{deploy.ErrDeploymentHeadChanged, CodeDeploymentHeadChanged},
		{deploy.ErrReleaseUnavailable, CodeReleaseUnavailable},
		{deploy.ErrReleaseDrift, CodeReleaseDrift},
	} {
		if errors.Is(err, refusal.err) {
			return &Error{Code: refusal.code, Message: refusal.err.Error()}
		}
	}
	return refusal(op, err)
}

func (s *Service) releaseActionApp(ctx context.Context, id Identity, ref string, expected *int64) (int64, error) {
	if err := requireWrite(id); err != nil {
		return 0, err
	}
	if s.ingressDeploy != nil {
		return 0, &Error{Code: CodeIngressLocked, Message: "apply settings and rollback are locked while ingress owns the gateway; use krill ingress return"}
	}
	if expected == nil || *expected < 0 {
		return 0, Invalid("expected_latest_deployment_id is required and must be non-negative; read the application's deployment history first")
	}
	app, err := s.resolveApp(ctx, id, ref)
	if err != nil {
		return 0, err
	}
	if s.dep == nil {
		return 0, errors.New("release action: no deployer configured")
	}
	return app.ID, nil
}

func (s *Service) ApplySettings(ctx context.Context, id Identity, ref string, in ApplySettingsInput) (DeployAccepted, error) {
	appID, err := s.releaseActionApp(ctx, id, ref, in.ExpectedLatestDeploymentID)
	if err != nil {
		return DeployAccepted{}, err
	}
	deploymentID, err := s.dep.EnqueueApplySettingsIfLatest(ctx, appID, *in.ExpectedLatestDeploymentID)
	if err != nil {
		return DeployAccepted{}, releaseActionError("apply settings", err)
	}
	return DeployAccepted{DeploymentID: deploymentID, Status: "running"}, nil
}

func (s *Service) Rollback(ctx context.Context, id Identity, ref string, in RollbackInput) (RollbackAccepted, error) {
	appID, err := s.releaseActionApp(ctx, id, ref, in.ExpectedLatestDeploymentID)
	if err != nil {
		return RollbackAccepted{}, err
	}
	if in.SourceDeploymentID <= 0 {
		return RollbackAccepted{}, Invalid("source_deployment_id must be a positive deployment ID")
	}
	belongs, err := s.q.DeploymentBelongsToApp(ctx, db.DeploymentBelongsToAppParams{ID: in.SourceDeploymentID, ApplicationID: appID})
	if err != nil {
		return RollbackAccepted{}, fmt.Errorf("read rollback deployment: %w", err)
	}
	if !belongs {
		return RollbackAccepted{}, NotFound("no such deployment in this application")
	}
	deploymentID, err := s.dep.EnqueueRollbackIfLatest(ctx, appID, in.SourceDeploymentID, *in.ExpectedLatestDeploymentID)
	if err != nil {
		return RollbackAccepted{}, releaseActionError("rollback", err)
	}
	return RollbackAccepted{
		DeployAccepted:     DeployAccepted{DeploymentID: deploymentID, Status: "running"},
		SourceDeploymentID: in.SourceDeploymentID,
		Scope:              "Rolls out the historical pinned image, runtime settings and environment; restores the saved runtime fields after convergence. Skips predeploy. Does not restore routes, infrastructure, volume contents or database schema/data.",
	}, nil
}
