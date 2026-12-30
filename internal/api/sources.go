package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/hostshare"
)

type AppSourceResult struct {
	ID         int64  `json:"id"`
	SourceType string `json:"source_type"`
	Revision   string `json:"revision"`
	Redacted   bool   `json:"redacted,omitempty"`
	SourceCoordinates
}

type SourceSaved struct {
	ID         int64  `json:"id"`
	Revision   string `json:"revision"`
	Changed    bool   `json:"changed"`
	NextAction string `json:"next_action"`
}

type GitAppCreated struct {
	ID            int64  `json:"id"`
	EnvironmentID int64  `json:"environment_id"`
	Domain        string `json:"domain"`
	Created       bool   `json:"created"`
}

func CheckSourceAccess(id Identity, write bool) error {
	if write {
		if id.CanOperateLink() {
			return nil
		}
		return Forbidden("live operator rights required for source changes")
	}
	if id.Level.Valid() && (id.Role == auth.RoleMember || id.orgAdmin()) {
		return nil
	}
	return Forbidden("live organization membership required")
}

func (s *Service) AppSource(ctx context.Context, id Identity, ref string, raw []byte) (AppSourceResult, error) {
	var out AppSourceResult
	if err := CheckSourceAccess(id, false); err != nil {
		return out, err
	}
	in, err := decodeSource(ref, 0, raw, false, true)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if s.ingressRead != nil || s.ingressDeploy != nil {
		return out, &Error{Code: CodeIngressLocked, Message: IngressGatewayLockedMessage}
	}
	selector, err := parseAppRef(id.OrgID, in.app)
	if err != nil {
		return out, err
	}
	rows, err := s.q.SourceTargets(ctx, db.SourceTargetsParams(selector))
	if err != nil {
		return out, sourceError(err)
	}
	if err := checkAppMatches(len(rows)); err != nil {
		return out, err
	}
	row := rows[0]
	out = safeAppSource(db.Application{ID: row.ID, SourceType: row.SourceType,
		Image: row.Image, Tag: row.Tag, GitUrl: row.GitUrl, GitBranch: row.GitBranch, DockerfilePath: row.DockerfilePath})
	out.Revision = hashSourceRevision(id.OrgID, row.Version)
	return out, nil
}

func safeAppSource(a db.Application) AppSourceResult {
	out := AppSourceResult{ID: a.ID, SourceType: a.SourceType}
	coordinates := storedSource(a)
	keep := func(value string, valid bool) string {
		if valid {
			return value
		}
		out.Redacted = true
		return ""
	}
	if a.SourceType == "dockerfile" {
		out.GitURL = keep(coordinates.GitURL, validGitSourceURL(coordinates.GitURL))
		out.GitBranch = keep(coordinates.GitBranch, validGitBranch(coordinates.GitBranch))
		out.DockerfilePath = keep(coordinates.DockerfilePath, validDockerfile(coordinates.DockerfilePath))
	} else {
		out.Image = keep(coordinates.Image, imageRepository(coordinates.Image) != "")
		out.Tag = keep(coordinates.Tag, validSourceTag(coordinates.Tag))
	}
	return out
}

func storedSource(a db.Application) SourceCoordinates {
	if a.SourceType == "image" {
		return SourceCoordinates{Image: a.Image, Tag: a.Tag}
	}
	branch, file := a.GitBranch, a.DockerfilePath
	if branch == "" {
		branch = "main"
	}
	if file == "" {
		file = "Dockerfile"
	}
	return SourceCoordinates{GitURL: a.GitUrl, GitBranch: branch, DockerfilePath: file}
}

func sourceRevision(ctx context.Context, q *db.Queries, orgID, appID int64) (string, error) {
	version, err := q.SourceRowVersion(ctx, appID)
	if err != nil {
		return "", err
	}
	return hashSourceRevision(orgID, version), nil
}

func hashSourceRevision(orgID int64, version string) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "source-v1:%d:%s", orgID, version)))
}

func (s *Service) SaveAppSource(ctx context.Context, id Identity, ref string, raw []byte) (SourceSaved, error) {
	var out SourceSaved
	if err := CheckSourceAccess(id, true); err != nil {
		return out, err
	}
	in, err := decodeSource(ref, 0, raw, false, false)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	selector, err := parseAppRef(id.OrgID, in.app)
	if err != nil {
		return out, err
	}
	release, err := s.LockResourceWrite(ctx)
	if err != nil {
		return out, sourceError(err)
	}
	defer release()
	err = s.dep.WithSourceAdmission(ctx, func() error {
		return s.dep.WithConfigTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
			appID, err := lockResourceTarget(ctx, tx, id, selector)
			if err != nil {
				return err
			}
			q := db.New(tx)
			if err := lockSourceDomains(ctx, tx, appID); err != nil {
				return err
			}
			err = saveSource(ctx, q, id.OrgID, appID, in, &out)
			if _, public := errors.AsType[*Error](err); public || err == nil {
				if recheck := recheckAppTarget(ctx, tx, id, selector, appID); recheck != nil {
					return recheck
				}
				if recheck := lockRuntimeGrant(ctx, tx, id); recheck != nil {
					return recheck
				}
			}
			return err
		})
	})
	if err != nil {
		return SourceSaved{}, sourceError(err)
	}
	return out, nil
}

func lockSourceDomains(ctx context.Context, tx pgx.Tx, appID int64) error {
	_, err := tx.Exec(ctx, `SELECT id FROM domains WHERE application_id=$1 ORDER BY id FOR SHARE`, appID)
	return err
}

func saveSource(ctx context.Context, q *db.Queries, orgID, appID int64, in sourceRequest, out *SourceSaved) error {
	if err := CheckResourceIngress(ctx, q, appID); err != nil {
		return err
	}
	a, err := q.GetApplication(ctx, appID)
	if err != nil {
		return err
	}
	rev, err := sourceRevision(ctx, q, orgID, appID)
	if err != nil {
		return err
	}
	if rev != in.expected {
		return Conflict("source revision changed; read the saved source again")
	}
	if a.SourceType != in.kind {
		return Conflict("the application source type cannot be changed")
	}
	out.ID, out.Revision, out.NextAction = appID, rev, "none"
	if err := checkSourceBindings(ctx, q, orgID, a, in); err != nil {
		return err
	}
	if storedSource(a) == in.SourceCoordinates {
		return nil
	}
	if a.AutoDeploy {
		return Conflict("disable automatic deployments before changing source")
	}
	if in.kind == "dockerfile" && (a.GitCredentialID != nil || a.RegistryID != nil || a.BuildSecrets != "") {
		return Conflict("Git source changes are blocked while credentials or build secrets are configured")
	}
	if in.kind == "image" && a.RegistryID != nil && imageRepository(a.Image) != imageRepository(in.Image) {
		return Conflict("cannot change the repository of an application bound to a registry")
	}
	if n, err := q.CountRunningDeploymentsByApplication(ctx, appID); err != nil {
		return err
	} else if n != 0 {
		return Conflict("a deployment for this application is in progress")
	}
	if in.kind == "image" {
		err = q.UpdateApplicationImage(ctx, db.UpdateApplicationImageParams{ID: appID, Image: in.Image, Tag: in.Tag})
	} else {
		err = q.UpdateApplicationSource(ctx, db.UpdateApplicationSourceParams{ID: appID, GitUrl: in.GitURL, GitBranch: in.GitBranch, DockerfilePath: in.DockerfilePath})
	}
	if err != nil {
		return err
	}
	out.Changed, out.NextAction = true, "deploy"
	out.Revision, err = sourceRevision(ctx, q, orgID, appID)
	return err
}

func checkSourceBindings(ctx context.Context, q *db.Queries, orgID int64, a db.Application, in sourceRequest) error {
	if in.kind == "dockerfile" && a.GitCredentialID != nil {
		host, err := q.LockSourceGitHost(ctx, db.LockSourceGitHostParams{ID: *a.GitCredentialID, OrganizationID: orgID})
		if errors.Is(err, pgx.ErrNoRows) || err == nil && deploy.CheckGitCredentialHost(in.GitURL, host) != nil {
			return Conflict("Git credential does not match the repository host")
		}
		if err != nil {
			return err
		}
	}
	if in.kind == "image" && a.RegistryID != nil {
		host, err := q.LockSourceRegistryHost(ctx, db.LockSourceRegistryHostParams{ID: *a.RegistryID, OrganizationID: orgID})
		if errors.Is(err, pgx.ErrNoRows) || err == nil && deploy.CheckRegistryHost(in.Image, host) != nil {
			return Conflict("registry credential does not match the image host")
		}
		return err
	}
	return nil
}

func (s *Service) CreateGitApp(ctx context.Context, id Identity, envID int64, raw []byte) (GitAppCreated, error) {
	if err := CheckSourceAccess(id, true); err != nil {
		return GitAppCreated{}, err
	}
	in, err := decodeSource("", envID, raw, true, false)
	if err != nil {
		return GitAppCreated{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	release, err := s.LockResourceWrite(ctx)
	if err != nil {
		return GitAppCreated{}, sourceError(err)
	}
	defer release()
	for attempt := range 2 {
		var out GitAppCreated
		err := s.dep.WithConfigTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
			if err := lockRuntimeGrant(ctx, tx, id); err != nil {
				return err
			}
			q := db.New(tx)
			_, lookup := q.LockSourceCreationTarget(ctx, db.LockSourceCreationTargetParams{EnvID: in.env, OrgID: id.OrgID})
			if err := lockRuntimeGrant(ctx, tx, id); err != nil {
				return err
			}
			if lookup != nil {
				return lookup
			}
			out, err = createGitApp(ctx, tx, q, in, attempt == 0)
			if _, public := errors.AsType[*Error](err); public || err == nil {
				if recheck := lockRuntimeGrant(ctx, tx, id); recheck != nil {
					return recheck
				}
			}
			return err
		})
		if err == nil {
			return out, nil
		}
		// The panel can win either the natural key or the host between lookup and insert.
		if attempt != 0 || !sourceCollision(err) {
			return GitAppCreated{}, sourceError(err)
		}
	}
	return GitAppCreated{}, Conflict("application name or primary host is already taken")
}

func createGitApp(ctx context.Context, tx pgx.Tx, q *db.Queries, in sourceRequest, insert bool) (GitAppCreated, error) {
	out := GitAppCreated{EnvironmentID: in.env, Domain: in.domain}
	a, err := q.LockSourceCreationApp(ctx, db.LockSourceCreationAppParams{EnvironmentID: in.env, Name: in.name})
	if err == nil {
		if a.SourceType != "dockerfile" || storedSource(a) != in.SourceCoordinates || a.Port != in.port || a.Domain != in.domain {
			return out, Conflict("application name is already used with different settings")
		}
		if err := lockSourceDomains(ctx, tx, a.ID); err != nil {
			return out, err
		}
		domains, err := q.ListDomainsByApplication(ctx, a.ID)
		if err != nil {
			return out, err
		}
		for _, d := range domains {
			if d.IsPrimary && d.Host == in.domain && !d.Exposed && !d.Tls && !d.ViaRelay && !d.RedirectToPrimary && d.Paths == "" && d.BasicAuthUsers == "" && d.AllowedIps == "" {
				out.ID = a.ID
				return out, nil
			}
		}
		return out, Conflict("the application's primary host settings differ")
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	if !insert {
		return out, Conflict("application name or primary host is already taken")
	}
	a, err = hostshare.CreateApplicationTx(ctx, tx, db.CreateApplicationParams{
		EnvironmentID: in.env, Name: in.name, Port: in.port, Domain: in.domain,
		SourceType: "dockerfile", GitUrl: in.GitURL, GitBranch: in.GitBranch, DockerfilePath: in.DockerfilePath,
	})
	if err != nil {
		return out, err
	}
	out.ID, out.Created = a.ID, true
	return out, nil
}

func sourceCollision(err error) bool {
	host, reserved := errors.AsType[*hostshare.ConflictError](err)
	pg, unique := errors.AsType[*pgconn.PgError](err)
	return reserved && host != nil || unique && pg.Code == "23505"
}

func sourceError(err error) error {
	if public, ok := errors.AsType[*Error](err); ok {
		return public
	}
	pg, pgError := errors.AsType[*pgconn.PgError](err)
	switch {
	case pgError && pg.Code == "55P03":
		return Conflict("source credentials are busy; read the source again")
	case sourceCollision(err):
		return Conflict("application name or primary host is already taken")
	case errors.Is(err, pgx.ErrNoRows):
		return NotFound("source target not found")
	case errors.Is(err, deploy.ErrSourceBusy):
		return Conflict("deployment admission is busy; read the source again")
	case errors.Is(err, deploy.ErrConfigTransactionsUnavailable), errors.Is(err, deploy.ErrDeployerStopped), errors.Is(err, context.DeadlineExceeded):
		return Unavailable("source settings are unavailable")
	default:
		return fmt.Errorf("source settings transaction failed (%T)", err)
	}
}
