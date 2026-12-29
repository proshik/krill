package api

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/org"
)

const (
	WorkspaceCreateProject     = "create-project"
	WorkspaceCreateEnvironment = "create-environment"
	WorkspaceRenameProject     = "rename-project"
	workspaceReceiptLimit      = 1 << 20
)

type WorkspaceChange struct {
	ID        int64    `json:"id"`
	ProjectID int64    `json:"project_id"`
	Name      string   `json:"name"`
	Slug      string   `json:"slug"`
	Path      []string `json:"path"`
	Revision  string   `json:"revision"`
	Created   *bool    `json:"created,omitempty"`
	Changed   *bool    `json:"changed,omitempty"`
}

type workspaceWrite struct {
	projectID                         int64
	name, slug, description, revision string
}

func decodeWorkspaceWrite(action string, pathProjectID int64, raw []byte) (workspaceWrite, error) {
	in := workspaceWrite{projectID: pathProjectID}
	fields := map[string]any{"name": &in.name}
	switch action {
	case WorkspaceCreateProject:
		fields["description"] = &in.description
	case WorkspaceCreateEnvironment, WorkspaceRenameProject:
		fields["expected_revision"] = &in.revision
		if pathProjectID == 0 {
			fields["project_id"] = &in.projectID
		}
	default:
		return in, Invalid("unknown workspace action")
	}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || strings.ContainsRune(in.name, 0) || strings.ContainsRune(in.description, 0) {
		return in, Invalid("invalid workspace request")
	}
	if action != WorkspaceCreateProject {
		_, err := hex.DecodeString(in.revision)
		if in.projectID <= 0 || len(in.revision) != 64 || err != nil || strings.ToLower(in.revision) != in.revision {
			return in, Invalid("positive project ID and current revision required")
		}
	}
	if action == WorkspaceRenameProject {
		name, err := org.ProjectDisplayName(in.name)
		if err != nil {
			return in, Invalid("project name is required")
		}
		in.name = name
	} else if in.slug = org.Slugify(in.name); in.slug == "" {
		return in, Invalid("name must yield a nonempty slug")
	}
	return in, nil
}

func (s *Service) ChangeWorkspace(ctx context.Context, id Identity, action string, pathProjectID int64, raw []byte) (WorkspaceChange, error) {
	var out WorkspaceChange
	if err := CheckWorkspaceAccess(id, true); err != nil {
		return out, err
	}
	in, err := decodeWorkspaceWrite(action, pathProjectID, raw)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	release, err := s.LockResourceWrite(ctx)
	if err != nil {
		return out, workspaceError(err)
	}
	defer release()
	err = s.envTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		check := func() error {
			err := lockRuntimeGrant(ctx, tx, id)
			var e *Error
			if errors.As(err, &e) && e.Code == CodeForbidden {
				return Forbidden("workspace access no longer valid")
			}
			return err
		}
		if err := check(); err != nil {
			return err
		}
		q := s.q.WithTx(tx)
		_, orgErr := q.LockWorkspaceOrganization(ctx, id.OrgID)
		if err := check(); err != nil {
			return err
		}
		if orgErr != nil {
			return orgErr
		}
		if action == WorkspaceCreateProject {
			out, err = createWorkspaceProject(ctx, q, id.OrgID, in)
		} else {
			p, projectErr := q.LockWorkspaceProject(ctx, db.LockWorkspaceProjectParams{OrgID: id.OrgID, ProjectID: in.projectID})
			if err := check(); err != nil {
				return err
			}
			if projectErr != nil {
				return projectErr
			}
			revision := projectRevision(id.OrgID, p.ID, p.RowVersion, p.Name)
			if revision != in.revision {
				return Conflict("project changed; read the workspace again")
			}
			if action == WorkspaceCreateEnvironment {
				out, err = createWorkspaceEnvironment(ctx, q, p, in)
			} else {
				out, err = renameWorkspaceProject(ctx, q, id.OrgID, p, in.name)
			}
		}
		if err == nil {
			var receipt []byte
			receipt, err = json.Marshal(out)
			if len(receipt)+1 > workspaceReceiptLimit {
				err = Invalid("workspace receipt is too large; shorten the project or environment name")
			}
		}
		if grantErr := check(); grantErr != nil {
			return grantErr
		}
		return err
	})
	if err != nil {
		return WorkspaceChange{}, workspaceError(err)
	}
	return out, nil
}

func createWorkspaceProject(ctx context.Context, q *db.Queries, orgID int64, in workspaceWrite) (WorkspaceChange, error) {
	key := db.WorkspaceProjectBySlugParams{OrganizationID: orgID, Slug: in.slug}
	row, err := q.WorkspaceProjectBySlug(ctx, key)
	created := false
	var projectID int64
	if errors.Is(err, pgx.ErrNoRows) {
		if err := checkWorkspaceProjectName(ctx, q, orgID, 0, in.name); err != nil {
			return WorkspaceChange{}, err
		}
		projectID, err = q.CreateWorkspaceProject(ctx, db.CreateWorkspaceProjectParams{OrganizationID: orgID, Name: in.name, Slug: in.slug, Description: in.description})
		created = err == nil
		if errors.Is(err, pgx.ErrNoRows) {
			row, err = q.WorkspaceProjectBySlug(ctx, key)
		}
	}
	if err != nil {
		return WorkspaceChange{}, err
	}
	if !created {
		if row.Name != in.name || row.Description != in.description {
			return WorkspaceChange{}, Conflict("project slug is already taken")
		}
		projectID = row.ID
	}
	p, err := q.LockWorkspaceProject(ctx, db.LockWorkspaceProjectParams{OrgID: orgID, ProjectID: projectID})
	if err != nil {
		return WorkspaceChange{}, err
	}
	out := workspaceProjectReceipt(orgID, p)
	out.Created = &created
	return out, nil
}

func createWorkspaceEnvironment(ctx context.Context, q *db.Queries, p db.LockWorkspaceProjectRow, in workspaceWrite) (WorkspaceChange, error) {
	id, err := q.CreateWorkspaceEnvironment(ctx, db.CreateWorkspaceEnvironmentParams{ProjectID: p.ID, Name: in.name, Slug: in.slug})
	created := err == nil
	if errors.Is(err, pgx.ErrNoRows) {
		row, readErr := q.WorkspaceEnvironmentBySlug(ctx, db.WorkspaceEnvironmentBySlugParams{ProjectID: p.ID, Slug: in.slug})
		if readErr != nil {
			return WorkspaceChange{}, readErr
		}
		if row.Name != in.name {
			return WorkspaceChange{}, Conflict("environment slug is already taken")
		}
		id, err = row.ID, nil
	}
	if err != nil {
		return WorkspaceChange{}, err
	}
	return WorkspaceChange{ID: id, ProjectID: p.ID, Name: in.name, Slug: in.slug, Path: []string{p.Name, in.name}, Revision: in.revision, Created: &created}, nil
}

func checkWorkspaceProjectName(ctx context.Context, q *db.Queries, orgID, except int64, name string) error {
	taken, err := q.WorkspaceProjectNameTaken(ctx, db.WorkspaceProjectNameTakenParams{OrgID: orgID, Name: name, ExceptID: except})
	if err != nil {
		return err
	}
	if taken {
		return Conflict("project name is already taken")
	}
	return nil
}

func renameWorkspaceProject(ctx context.Context, q *db.Queries, orgID int64, p db.LockWorkspaceProjectRow, name string) (WorkspaceChange, error) {
	changed := p.Name != name
	if changed {
		if err := checkWorkspaceProjectName(ctx, q, orgID, p.ID, name); err != nil {
			return WorkspaceChange{}, err
		}
		if err := q.UpdateProjectName(ctx, db.UpdateProjectNameParams{ID: p.ID, Name: name}); err != nil {
			return WorkspaceChange{}, err
		}
		var err error
		p, err = q.LockWorkspaceProject(ctx, db.LockWorkspaceProjectParams{OrgID: orgID, ProjectID: p.ID})
		if err != nil {
			return WorkspaceChange{}, err
		}
	}
	out := workspaceProjectReceipt(orgID, p)
	out.Changed = &changed
	return out, nil
}

func workspaceProjectReceipt(orgID int64, p db.LockWorkspaceProjectRow) WorkspaceChange {
	return WorkspaceChange{ID: p.ID, ProjectID: p.ID, Name: p.Name, Slug: p.Slug, Path: []string{p.Name}, Revision: projectRevision(orgID, p.ID, p.RowVersion, p.Name)}
}
