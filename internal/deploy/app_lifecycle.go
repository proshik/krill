package deploy

import (
	"context"
	"errors"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
)

// DeployApp admits a stock deploy for an already authorized application. A
// complete image override travels with the job, never ahead of admission.
func (d *Deployer) DeployApp(app db.Application, trigger, image, tag string) (int64, error) {
	if d == nil {
		return 0, errors.New("no deployer configured")
	}
	if app.SourceType == "image" && image != "" && tag != "" {
		return d.enqueue(app.ID, trigger, job{image: image, tag: tag, expectedSource: &app})
	}
	if trigger == TriggerWebhook {
		return d.enqueue(app.ID, trigger, job{expectedSource: &app})
	}
	return d.EnqueueErr(app.ID, trigger)
}

func (d *Deployer) DeployGitApp(app db.Application, trigger string, git GitSource) (int64, error) {
	if d == nil {
		return 0, errors.New("no deployer configured")
	}
	return d.enqueue(app.ID, trigger, job{git: &git, expectedSource: &app})
}

const (
	ReloadState   = "state"
	ReloadRestart = "restart"
	ReloadDeploy  = "deploy"
)

type ReloadResult struct {
	Stage        string // last operation attempted, even on failure
	DeploymentID int64
}

func ReloadApp(ctx context.Context, d *Deployer, engine docker.Engine, app db.Application, trigger string) (ReloadResult, error) {
	if engine == nil {
		return ReloadResult{Stage: ReloadState}, errors.New("no docker engine configured")
	}
	name := docker.ServiceName(app.ID)
	state, err := engine.ServiceState(ctx, name)
	if err != nil {
		return ReloadResult{Stage: ReloadState}, err
	}
	if state.Found && state.Desired > 0 {
		return ReloadResult{Stage: ReloadRestart}, engine.ServiceRestart(ctx, name)
	}
	// Restarting a stopped spec could revive an obsolete network attachment.
	id, err := d.DeployApp(app, trigger, "", "")
	return ReloadResult{Stage: ReloadDeploy, DeploymentID: id}, err
}

type StopResult struct {
	Cancelled []int64
	Scaled    bool
	FailedAt  string
}

const (
	StopCancel = "cancel"
	StopScale  = "scale"
	StopStatus = "status"
)

func StopApplication(ctx context.Context, d *Deployer, engine docker.Engine, appID int64, by string) (StopResult, error) {
	if engine == nil {
		return StopResult{FailedAt: StopScale}, errors.New("no docker engine configured")
	}
	if d == nil {
		return StopResult{FailedAt: StopCancel}, errors.New("no deployer configured")
	}
	// StopApp can fail before scale, inside it, or afterwards while finishing
	// a deployment or reporting a cancellation that could not be persisted.
	var result StopResult
	cancelled, err := d.StopApp(ctx, appID, by, func(ctx context.Context) error {
		if err := engine.ServiceScale(ctx, docker.ServiceName(appID), 0); err != nil {
			result.FailedAt = StopScale
			return err
		}
		result.Scaled = true
		return nil
	})
	result.Cancelled = cancelled
	if err != nil {
		if result.FailedAt == "" {
			result.FailedAt = StopCancel
		}
		return result, err
	}
	if err := d.store.SetStatus(ctx, appID, StatusIdle); err != nil {
		result.FailedAt = StopStatus
		return result, err
	}
	return result, nil
}
