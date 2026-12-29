package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
)

type WorkspaceCounts struct {
	Applications int64 `json:"applications"`
	Systems      int64 `json:"systems"`
	Databases    int64 `json:"databases"`
	Buckets      int64 `json:"buckets"`
}

type WorkspaceAppStatuses struct {
	Running   int64 `json:"running"`
	Idle      int64 `json:"idle"`
	Deploying int64 `json:"deploying"`
	Error     int64 `json:"error"`
	Unknown   int64 `json:"unknown"`
}

type WorkspaceEnvironment struct {
	ID        int64    `json:"id"`
	ProjectID int64    `json:"project_id"`
	Name      string   `json:"name"`
	Slug      string   `json:"slug"`
	Path      []string `json:"path"`
	WorkspaceCounts
	AppStatuses WorkspaceAppStatuses `json:"app_statuses"`
}

type WorkspaceProject struct {
	ID           int64                  `json:"id"`
	Name         string                 `json:"name"`
	Slug         string                 `json:"slug"`
	Path         []string               `json:"path"`
	Revision     string                 `json:"revision"`
	Environments []WorkspaceEnvironment `json:"environments"`
}

type WorkspaceCatalog struct {
	OrganizationID   int64  `json:"organization_id"`
	StatusSource     string `json:"status_source"`
	ProjectCount     int64  `json:"project_count"`
	EnvironmentCount int64  `json:"environment_count"`
	WorkspaceCounts
	Projects []WorkspaceProject `json:"projects"`
}

type WorkspaceMatch struct {
	Kind          string   `json:"kind"`
	ID            int64    `json:"id"`
	Name          string   `json:"name"`
	ProjectID     int64    `json:"project_id,omitempty"`
	EnvironmentID int64    `json:"environment_id,omitempty"`
	ServerID      int64    `json:"server_id,omitempty"`
	Path          []string `json:"path"`
}

type WorkspaceSearch struct {
	OrganizationID int64            `json:"organization_id"`
	Matches        []WorkspaceMatch `json:"matches"`
}

func CheckWorkspaceAccess(id Identity, write bool) error {
	if write {
		if id.CanOperateLink() {
			return nil
		}
	} else if id.Level.Valid() && (id.Role == auth.RoleMember || id.orgAdmin()) {
		return nil
	}
	return Forbidden("insufficient workspace access")
}

func WorkspaceProjectID(raw string) (int64, error) {
	id, err := strconv.ParseUint(raw, 10, 63)
	if err != nil || id == 0 {
		return 0, Invalid("positive decimal project_id required")
	}
	return int64(id), nil
}

func DecodeWorkspaceRead(raw []byte, search bool) (int64, string, error) {
	if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	var project *int64
	var term string
	fields := map[string]any{"project_id": &project}
	if search {
		fields["q"] = &term
	}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || (project != nil && *project <= 0) {
		return 0, "", Invalid("invalid workspace query")
	}
	if project == nil {
		return 0, term, nil
	}
	return *project, term, nil
}

func projectRevision(orgID, projectID int64, rowVersion, name string) string {
	hash := sha256.Sum256(fmt.Appendf(nil, "krill-workspace-project-v1\x00%d\x00%d\x00%s\x00%s", orgID, projectID, rowVersion, name))
	return hex.EncodeToString(hash[:])
}

func (s *Service) WorkspaceCatalog(ctx context.Context, id Identity, projectID int64) (WorkspaceCatalog, error) {
	var out WorkspaceCatalog
	if err := CheckWorkspaceAccess(id, false); err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := s.q.WorkspaceCatalog(ctx, db.WorkspaceCatalogParams{OrgID: id.OrgID, ProjectID: projectID})
	if err != nil {
		return out, workspaceError(err)
	}
	var rows []struct {
		WorkspaceProject
		RowVersion string `json:"row_version"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return out, workspaceError(err)
	}
	out = WorkspaceCatalog{OrganizationID: id.OrgID, StatusSource: "stored", ProjectCount: int64(len(rows)), Projects: make([]WorkspaceProject, 0, len(rows))}
	for _, row := range rows {
		p := row.WorkspaceProject
		p.Path = []string{p.Name}
		p.Revision = projectRevision(id.OrgID, p.ID, row.RowVersion, p.Name)
		out.EnvironmentCount += int64(len(p.Environments))
		for i := range p.Environments {
			e := &p.Environments[i]
			e.Path = []string{p.Name, e.Name}
			out.Applications += e.Applications
			out.Systems += e.Systems
			out.Databases += e.Databases
			out.Buckets += e.Buckets
		}
		out.Projects = append(out.Projects, p)
	}
	return out, nil
}

var workspaceLikeEscape = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func (s *Service) WorkspaceSearch(ctx context.Context, id Identity, term string, projectID int64) (WorkspaceSearch, error) {
	var out WorkspaceSearch
	if err := CheckWorkspaceAccess(id, false); err != nil {
		return out, err
	}
	if len(term) > 512 || !utf8.ValidString(term) || strings.ContainsRune(term, 0) {
		return out, Invalid("invalid workspace search term")
	}
	var pattern string
	if term != "" {
		pattern = "%" + workspaceLikeEscape.Replace(term) + "%"
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := s.q.WorkspaceSearch(ctx, db.WorkspaceSearchParams{OrgID: id.OrgID, ProjectID: projectID, Pattern: pattern})
	if err != nil {
		return out, workspaceError(err)
	}
	out.OrganizationID = id.OrgID
	if err := json.Unmarshal(raw, &out.Matches); err != nil {
		return WorkspaceSearch{}, workspaceError(err)
	}
	return out, nil
}

func workspaceError(err error) error {
	var public *Error
	var pg *pgconn.PgError
	switch {
	case err == nil, errors.As(err, &public):
		return err
	case errors.Is(err, pgx.ErrNoRows):
		return NotFound("workspace target not found")
	case errors.As(err, &pg) && pg.Code == "23505":
		return Conflict("workspace name is already taken")
	case errors.Is(err, deploy.ErrConfigTransactionsUnavailable), errors.Is(err, context.DeadlineExceeded):
		return Unavailable("workspace temporarily unavailable")
	default:
		return fmt.Errorf("workspace backend failure (%T)", err)
	}
}
