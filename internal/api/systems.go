package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
)

type SystemGroup struct {
	ID     int64   `json:"id"`
	Name   string  `json:"name"`
	AppIDs []int64 `json:"app_ids"`
}

type EnvironmentSystems struct {
	EnvironmentID int64         `json:"environment_id"`
	Groups        []SystemGroup `json:"groups"`
	Revision      string        `json:"revision"`
}

type systemSnapshot struct {
	EnvironmentSystems
	ApplicationIDs []int64 `json:"application_ids"`
}

func CheckSystemsAccess(id Identity, action string) error {
	switch action {
	case "schema", "systems":
		if id.Level.Valid() && (id.Role == auth.RoleMember || id.orgAdmin()) {
			return nil
		}
	case "topology":
		if id.Level.Valid() && id.orgAdmin() {
			return nil
		}
	default:
		if id.CanOperateLink() {
			return nil
		}
	}
	return Forbidden("insufficient systems access")
}

func systemsError(err error) error {
	var public *Error
	var pg *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &public):
		return public
	case errors.Is(err, pgx.ErrNoRows):
		return NotFound("system target not found")
	case errors.As(err, &pg) && pg.Code == "23505":
		return Conflict("system name already exists")
	case errors.Is(err, deploy.ErrConfigTransactionsUnavailable), errors.Is(err, context.DeadlineExceeded):
		return Unavailable("systems temporarily unavailable")
	default:
		return fmt.Errorf("systems backend failure (%T)", err)
	}
}

func readSystemSnapshot(ctx context.Context, q *db.Queries, orgID, envID int64) (systemSnapshot, error) {
	var out systemSnapshot
	raw, err := q.AgentSystems(ctx, db.AgentSystemsParams{OrgID: orgID, EnvironmentID: envID})
	if err != nil {
		return out, systemsError(err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, systemsError(err)
	}
	canonical, err := json.Marshal(out)
	if err != nil {
		return out, systemsError(err)
	}
	rev := sha256.Sum256(append([]byte("krill-systems-v1\x00"), canonical...))
	out.Revision = hex.EncodeToString(rev[:])
	return out, nil
}

func (s *Service) ReadSystems(ctx context.Context, id Identity, envID int64) (EnvironmentSystems, error) {
	if err := CheckSystemsAccess(id, "systems"); err != nil {
		return EnvironmentSystems{}, err
	}
	if envID <= 0 {
		return EnvironmentSystems{}, Invalid("positive environment_id required")
	}
	out, err := readSystemSnapshot(ctx, s.q, id.OrgID, envID)
	return out.EnvironmentSystems, err
}

// LockGrouping orders the panel and bearer writers on the same environment.
func LockGrouping(ctx context.Context, q *db.Queries, orgID, projectID, envID int64) error {
	p, err := q.LockSystemProject(ctx, db.LockSystemProjectParams{OrgID: orgID, EnvironmentID: envID})
	if err != nil {
		return err
	}
	if projectID != 0 && projectID != p {
		return pgx.ErrNoRows
	}
	if _, err := q.LockSystemEnvironment(ctx, db.LockSystemEnvironmentParams{EnvironmentID: envID, ProjectID: p}); err != nil {
		return err
	}
	_, err = q.LockSystemApplications(ctx, envID)
	return err
}

func DecodeSystemsSelector(raw []byte, topology bool) (int64, error) {
	var id *int64
	field := "environment_id"
	if topology {
		field = "project_id"
	}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, map[string]any{field: &id}) ||
		(id == nil && !topology) || (id != nil && *id <= 0) {
		return 0, Invalid("invalid systems selector")
	}
	if id == nil {
		return 0, nil
	}
	return *id, nil
}
