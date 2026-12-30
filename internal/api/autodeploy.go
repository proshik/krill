package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/webhook"
)

const AutoDeployBodyLimit = 4096

var (
	autoDeployRevision          = regexp.MustCompile(`^[0-9a-f]{64}$`)
	autoDeployHex               = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	ErrAutoDeployOutcomeUnknown = Unavailable("auto-deploy outcome unknown; read status before taking further action")
)

type AutoDeployStatus struct {
	AppID                int64  `json:"app_id"`
	Kind                 string `json:"kind"`
	Enabled              bool   `json:"enabled"`
	CredentialConfigured bool   `json:"credential_configured"`
	Revision             string `json:"revision"`
}

type AutoDeploySaved struct {
	AutoDeployStatus
	Changed bool `json:"changed"`
}

type AutoDeployChange struct {
	Kind, Revision, Credential     string
	Enabled, Confirm, ChannelReady bool
}

func CheckAutoDeployAccess(id Identity, write, credential bool) error {
	if write {
		if !id.CanOperateLink() || credential && id.Role != auth.RoleOwner {
			return Forbidden("live operator rights required; credential changes also require organization owner")
		}
		return nil
	}
	return CheckSourceAccess(id, false)
}

func AutoDeployProtected(protected bool) error {
	if !protected || !secret.Enabled() {
		return Conflict("protected_channel_required: HTTPS and storage encryption are required")
	}
	return nil
}

func (in AutoDeployChange) validate(credential bool) error {
	if (in.Kind != "github_push" && in.Kind != "ci_deploy_hook") || !autoDeployRevision.MatchString(in.Revision) || credential && !autoDeployHex.MatchString(in.Credential) {
		return Invalid("invalid auto-deploy request")
	}
	if !in.Confirm {
		return Conflict("confirmation_required: confirm the exact auto-deploy change")
	}
	if credential && !in.ChannelReady {
		return Conflict("protected_channel_required: prepare protected transfer before saving the credential")
	}
	return nil
}

func autoDeploySelector(orgID int64, ref string) (db.LockResourceTargetsParams, error) {
	s, err := parseAppRef(orgID, ref)
	if err == nil && s.ByID && (s.AppID <= 0 || strconv.FormatInt(s.AppID, 10) != ref) {
		return s, Invalid("expected a positive decimal application id")
	}
	return s, err
}

func autoDeployProjection(orgID, appID int64, source, version string, enabled, configured bool) (AutoDeployStatus, error) {
	var kind string
	switch source {
	case "image":
		kind = "ci_deploy_hook"
	case "dockerfile":
		kind = "github_push"
	default:
		return AutoDeployStatus{}, Conflict("wrong_hook_kind: unsupported application source")
	}
	return AutoDeployStatus{appID, kind, enabled, configured, autoDeployVersion(orgID, version)}, nil
}

func autoDeployVersion(orgID int64, version string) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "autodeploy-v1:%d:%s", orgID, version)))
}

func autoDeployMatches(n int) error {
	if n > 1 {
		return Conflict("ambiguous application path; use the numeric application id")
	}
	return checkAppMatches(n)
}

func autoDeployTargets(ctx context.Context, q *db.Queries, target db.LockResourceTargetsParams, reader *Identity) ([]db.AutoDeployTargetsRow, error) {
	params := db.AutoDeployTargetsParams{OrgID: target.OrgID, ByID: target.ByID, AppID: target.AppID,
		ProjectName: target.ProjectName, EnvName: target.EnvName, AppName: target.AppName}
	if reader != nil {
		if reader.TokenID <= 0 {
			return nil, Forbidden("live organization membership required")
		}
		params.ReadTokenID, params.ReadUserID, params.ReadLevel = reader.TokenID, reader.UserID, string(reader.Level)
	}
	rows, err := q.AutoDeployTargets(ctx, params)
	if err != nil {
		return nil, err
	}
	if !rows[0].Allowed {
		return nil, Forbidden("auto-deploy read access expired")
	}
	if rows[0].ID == 0 {
		return nil, nil
	}
	return rows, nil
}

func readAutoDeploy(ctx context.Context, q *db.Queries, target db.LockResourceTargetsParams, reader *Identity) (AutoDeployStatus, error) {
	rows, err := autoDeployTargets(ctx, q, target, reader)
	if err != nil {
		return AutoDeployStatus{}, autoDeployError(err)
	}
	if err := autoDeployMatches(len(rows)); err != nil {
		return AutoDeployStatus{}, err
	}
	a := rows[0]
	return autoDeployProjection(target.OrgID, a.ID, a.SourceType, a.Version, a.AutoDeploy, a.CredentialConfigured)
}

func PanelAutoDeploy(ctx context.Context, q *db.Queries, orgID, appID int64) (AutoDeployStatus, error) {
	return readAutoDeploy(ctx, q, db.LockResourceTargetsParams{OrgID: orgID, AppID: appID, ByID: true}, nil)
}

func (s *Service) AppAutoDeploy(ctx context.Context, id Identity, ref string, raw []byte) (AutoDeployStatus, error) {
	if err := CheckAutoDeployAccess(id, false, false); err != nil {
		return AutoDeployStatus{}, err
	}
	if s.ingressRead != nil || s.ingressDeploy != nil {
		return AutoDeployStatus{}, &Error{Code: CodeIngressLocked, Message: IngressGatewayLockedMessage}
	}
	if ref == "" && (len(raw) > AutoDeployBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, map[string]any{"app": &ref}) || ref == "") {
		return AutoDeployStatus{}, Invalid("expected exactly one application reference")
	}
	target, err := autoDeploySelector(id.OrgID, ref)
	if err != nil {
		return AutoDeployStatus{}, err
	}
	return readAutoDeploy(ctx, s.q, target, &id)
}

func (s *Service) SaveAppAutoDeploy(ctx context.Context, id Identity, ref string, raw []byte, credential, protected bool) (AutoDeploySaved, error) {
	if err := CheckAutoDeployAccess(id, true, credential); err != nil {
		return AutoDeploySaved{}, err
	}
	var in AutoDeployChange
	fields := map[string]any{"kind": &in.Kind, "expected_revision": &in.Revision, "confirm": &in.Confirm}
	if ref == "" && !credential {
		fields["app"] = &ref
	}
	if credential {
		if err := AutoDeployProtected(protected); err != nil {
			return AutoDeploySaved{}, err
		}
		fields["secret"], fields["secure_channel_ready"] = &in.Credential, &in.ChannelReady
	} else {
		fields["enabled"] = &in.Enabled
	}
	if len(raw) > AutoDeployBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || len(fields) != 0 {
		return AutoDeploySaved{}, Invalid("invalid auto-deploy request")
	}
	if err := in.validate(credential); err != nil {
		return AutoDeploySaved{}, err
	}
	target, err := autoDeploySelector(id.OrgID, ref)
	if err != nil {
		return AutoDeploySaved{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	release, err := s.LockResourceWrite(ctx)
	if err != nil {
		return AutoDeploySaved{}, err
	}
	defer release()
	return writeAutoDeploy(ctx, s.dep, target, nil, in, credential, func(ctx context.Context, tx pgx.Tx) error {
		return lockAutoDeployGrant(ctx, tx, id, credential)
	})
}

func lockAutoDeployGrant(ctx context.Context, tx pgx.Tx, id Identity, owner bool) error {
	if !owner {
		return lockRuntimeGrant(ctx, tx, id)
	}
	var allowed bool
	err := tx.QueryRow(ctx, `WITH grants AS MATERIALIZED (
 SELECT t.expires_at FROM api_tokens t JOIN users u ON u.id=t.user_id
 JOIN members m ON m.user_id=t.user_id AND m.organization_id=t.org_id
 WHERE t.id=$1 AND t.user_id=$2 AND t.org_id=$3 AND t.level='operator' AND u.is_admin AND m.role='owner'
 FOR SHARE OF t,u,m
 ) SELECT EXISTS (SELECT 1 FROM grants WHERE expires_at IS NULL OR expires_at>clock_timestamp())`, id.TokenID, id.UserID, id.OrgID).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return Forbidden("live operator and organization owner rights required")
	}
	return nil
}

func SavePanelAutoDeploy(ctx context.Context, dep *deploy.Deployer, chain db.GetApplicationChainRow, in AutoDeployChange, credential, protected bool, grant func(context.Context, pgx.Tx) error) (AutoDeploySaved, error) {
	if credential {
		if err := AutoDeployProtected(protected); err != nil {
			return AutoDeploySaved{}, err
		}
	}
	if err := in.validate(credential); err != nil {
		return AutoDeploySaved{}, err
	}
	target := db.LockResourceTargetsParams{OrgID: chain.OrgID, AppID: chain.AppID, ByID: true}
	return writeAutoDeploy(ctx, dep, target, &chain, in, credential, grant)
}

func writeAutoDeploy(ctx context.Context, dep *deploy.Deployer, target db.LockResourceTargetsParams, chain *db.GetApplicationChainRow, in AutoDeployChange, credential bool, grant func(context.Context, pgx.Tx) error) (AutoDeploySaved, error) {
	var out AutoDeploySaved
	awaitingCommit := false
	err := dep.WithSourceAdmission(ctx, func() error {
		return dep.WithConfigTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
			if err := grant(ctx, tx); err != nil {
				return err
			}
			q := db.New(tx)
			ids, err := q.LockResourceTargets(ctx, target)
			if err != nil {
				return err
			}
			if err := grant(ctx, tx); err != nil {
				return err
			}
			if err := autoDeployMatches(len(ids)); err != nil {
				return err
			}
			appID := ids[0]
			recheck := func() error {
				if err := grant(ctx, tx); err != nil {
					return err
				}
				if chain != nil {
					actual, err := q.GetApplicationChain(ctx, appID)
					if err != nil {
						return err
					}
					if actual != *chain {
						return NotFound("application not found")
					}
				} else if !target.ByID {
					matches, err := autoDeployTargets(ctx, q, target, nil)
					if err != nil {
						return err
					}
					if err := autoDeployMatches(len(matches)); err != nil {
						return err
					}
					if matches[0].ID != appID {
						return Conflict("application changed; read auto-deploy status again")
					}
				}
				return nil
			}
			if err := lockSourceDomains(ctx, tx, appID); err != nil {
				return err
			}
			if err := recheck(); err != nil {
				return err
			}
			if err := CheckResourceIngress(ctx, q, appID); err != nil {
				return err
			}
			out, err = changeAutoDeploy(ctx, q, target.OrgID, appID, in, credential)
			var public *Error
			if err == nil || errors.As(err, &public) {
				if check := recheck(); check != nil {
					return check
				}
				if check := grant(ctx, tx); check != nil {
					return check
				}
			}
			awaitingCommit = err == nil && out.Changed
			return err
		})
	})
	if err != nil {
		if awaitingCommit {
			return AutoDeploySaved{}, ErrAutoDeployOutcomeUnknown
		}
		return AutoDeploySaved{}, autoDeployError(err)
	}
	return out, nil
}

func changeAutoDeploy(ctx context.Context, q *db.Queries, orgID, appID int64, in AutoDeployChange, credential bool) (AutoDeploySaved, error) {
	var out AutoDeploySaved
	a, err := q.GetApplication(ctx, appID)
	if err != nil {
		return out, err
	}
	version, err := q.SourceRowVersion(ctx, appID)
	if err != nil {
		return out, err
	}
	out.AutoDeployStatus, err = autoDeployProjection(orgID, appID, a.SourceType, version, a.AutoDeploy, a.WebhookSecret != "")
	if err != nil {
		return out, err
	}
	if in.Kind != out.Kind {
		return out, Conflict("wrong_hook_kind: read auto-deploy status again")
	}
	if in.Revision != out.Revision {
		return out, Conflict("stale_revision: read auto-deploy status again")
	}
	if credential {
		if a.AutoDeploy {
			return out, Conflict("hook_must_be_disabled: disable auto-deploy before changing the credential")
		}
		old, err := secret.Dec(a.WebhookSecret)
		if err != nil {
			return out, Conflict("credential_unreadable: recover storage encryption before replacing the credential")
		}
		if webhook.ConstantTimeEqual(old, in.Credential) {
			return out, Conflict("credential_unchanged: use a newly generated credential")
		}
		sealed := secret.Enc(in.Credential)
		if sealed == in.Credential {
			return out, Unavailable("could not encrypt the webhook credential")
		}
		if err := q.SetApplicationWebhookSecret(ctx, db.SetApplicationWebhookSecretParams{ID: appID, WebhookSecret: sealed}); err != nil {
			return out, err
		}
		out.Changed = true
		out.AutoDeployStatus.CredentialConfigured = true
	} else {
		if in.Enabled {
			value, err := secret.Dec(a.WebhookSecret)
			if err != nil {
				return out, Conflict("credential_unreadable: recover storage encryption before enabling auto-deploy")
			}
			if value == "" {
				return out, Conflict("credential_required: an organization owner must configure the credential")
			}
		}
		if a.AutoDeploy == in.Enabled {
			return out, nil
		}
		if err := q.SetApplicationAutoDeploy(ctx, db.SetApplicationAutoDeployParams{ID: appID, AutoDeploy: in.Enabled}); err != nil {
			return out, err
		}
		out.Changed, out.Enabled = true, in.Enabled
	}
	version, err = q.SourceRowVersion(ctx, appID)
	if err != nil {
		return out, err
	}
	out.Revision = autoDeployVersion(orgID, version)
	return out, nil
}

func autoDeployError(err error) error {
	var public *Error
	switch {
	case errors.As(err, &public):
		return public
	case errors.Is(err, pgx.ErrNoRows):
		return NotFound("application not found")
	case errors.Is(err, deploy.ErrSourceBusy), errors.Is(err, deploy.ErrDeployerStopped):
		return Unavailable("auto-deploy admission unavailable; read status before retrying")
	default:
		return Unavailable("auto-deploy settings unavailable; read status before retrying")
	}
}
