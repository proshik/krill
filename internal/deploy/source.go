package deploy

import (
	"context"
	"errors"
	"fmt"
	"time"

	db "github.com/proshik/krill/internal/database/gen"
)

var (
	ErrSourceChanged = errors.New("application source changed before admission")
	ErrSourceBusy    = errors.New("application source admission is busy")
)

type GitSource struct {
	URL, Branch, Dockerfile string
}

type sourceAdmissionStore interface {
	SourceApplication(context.Context, int64) (db.Application, error)
	SetApplicationGitSource(context.Context, int64, GitSource) error
}

func (d *Deployer) WithSourceAdmission(ctx context.Context, save func() error) error {
	if d == nil || d.stopping() {
		return ErrDeployerStopped
	}
	if !d.admitMu.TryLock() {
		return ErrSourceBusy
	}
	defer d.admitMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return save()
}

func (d *Deployer) checkSource(appID int64, expected *db.Application, trigger string) error {
	if expected == nil {
		return nil
	}
	store, ok := d.store.(sourceAdmissionStore)
	if !ok {
		return ErrConfigTransactionsUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	current, err := store.SourceApplication(ctx, appID)
	if err != nil {
		return fmt.Errorf("read source for admission: %w", err)
	}
	if current.SourceType != expected.SourceType || current.Image != expected.Image || current.Tag != expected.Tag ||
		current.GitUrl != expected.GitUrl || current.GitBranch != expected.GitBranch || current.DockerfilePath != expected.DockerfilePath ||
		trigger == TriggerWebhook && (!current.AutoDeploy || current.WebhookSecret != expected.WebhookSecret) {
		return ErrSourceChanged
	}
	return nil
}

func (s *DBStore) SourceApplication(ctx context.Context, id int64) (db.Application, error) {
	return s.q.GetApplication(ctx, id)
}

func (s *DBStore) SetApplicationGitSource(ctx context.Context, id int64, git GitSource) error {
	return s.q.UpdateApplicationSource(ctx, db.UpdateApplicationSourceParams{ID: id, GitUrl: git.URL, GitBranch: git.Branch, DockerfilePath: git.Dockerfile})
}

func CheckGitCredentialHost(gitURL, host string) error { return checkGitCredentialHost(gitURL, host) }

func CheckRegistryHost(image, registryURL string) error { return checkRegistryHost(image, registryURL) }
