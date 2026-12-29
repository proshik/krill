package api

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/proshik/krill/internal/auth"
	db "github.com/proshik/krill/internal/database/gen"
)

type DatabaseConsumer struct {
	AppID int64  `json:"app_id"`
	App   string `json:"app"`
	Var   string `json:"var"`
}

type LogicalDatabase struct {
	ID        int64              `json:"id"`
	Name      string             `json:"name"`
	ServerID  int64              `json:"server_id"`
	Server    string             `json:"server"`
	Consumers []DatabaseConsumer `json:"consumers"`
}

type DBLink struct {
	LinkID   int64  `json:"link_id"`
	Var      string `json:"var"`
	Field    string `json:"field"`
	Scheme   string `json:"scheme"`
	Kind     string `json:"kind"`
	TargetID int64  `json:"target_id"`
	Target   string `json:"target"`
	ServerID int64  `json:"server_id"`
	Server   string `json:"server"`
}

// DecodeDatabaseSelector keeps exact integer IDs and rejects duplicate MCP
// arguments before an SDK wrapper can normalize them.
func DecodeDatabaseSelector(raw []byte, key string, withID bool) (string, int64, error) {
	var ref string
	var id int64
	fields := map[string]any{key: &ref}
	if withID {
		fields["database_id"] = &id
	}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || len(fields) != 0 {
		return "", 0, Invalid("invalid database selector")
	}
	return ref, id, nil
}

func requireDatabaseRead(id Identity) error {
	if !id.Level.Valid() || id.Role != auth.RoleMember && !id.orgAdmin() {
		return Forbidden("database metadata requires organization membership")
	}
	return nil
}

func CheckDatabaseOperator(id Identity) error {
	if !id.CanOperateLink() {
		return Forbidden("requires an operator token with live organization and instance admin rights")
	}
	return nil
}

func databaseSelector(id Identity, env string, databaseID int64) (db.AgentLogicalDatabasesParams, error) {
	project, name, ok := strings.Cut(env, "/")
	if !ok || project == "" || name == "" || strings.Contains(name, "/") || !utf8.ValidString(env) || strings.ContainsRune(env, 0) {
		return db.AgentLogicalDatabasesParams{}, Invalid("expected project/environment")
	}
	return db.AgentLogicalDatabasesParams{OrgID: id.OrgID, ProjectName: project, EnvName: name, DatabaseID: databaseID}, nil
}

func databaseRows(ctx context.Context, q *db.Queries, selector db.AgentLogicalDatabasesParams) ([]LogicalDatabase, error) {
	rows, err := q.AgentLogicalDatabases(ctx, selector)
	if err != nil {
		return nil, runtimeError(err)
	}
	if len(rows) == 0 {
		return nil, NotFound("environment not found")
	}
	if rows[0].EnvID != rows[len(rows)-1].EnvID {
		return nil, Invalid("ambiguous environment path")
	}
	result := []LogicalDatabase{}
	for _, r := range rows {
		if r.DatabaseID == nil {
			continue
		}
		if r.ServerID == nil || r.VarName != nil && r.AppID == nil {
			return nil, NotFound("database not found")
		}
		if len(result) == 0 || result[len(result)-1].ID != *r.DatabaseID {
			result = append(result, LogicalDatabase{ID: *r.DatabaseID, Name: *r.DatabaseName, ServerID: *r.ServerID, Server: *r.ServerName, Consumers: []DatabaseConsumer{}})
		}
		if r.AppID != nil {
			d := &result[len(result)-1]
			d.Consumers = append(d.Consumers, DatabaseConsumer{AppID: *r.AppID, App: *r.AppName, Var: *r.VarName})
		}
	}
	if selector.DatabaseID != 0 && len(result) == 0 {
		return nil, NotFound("database not found")
	}
	return result, nil
}

func (s *Service) ListDatabases(ctx context.Context, id Identity, env string) ([]LogicalDatabase, error) {
	if err := requireDatabaseRead(id); err != nil {
		return nil, err
	}
	selector, err := databaseSelector(id, env, 0)
	if err != nil {
		return nil, err
	}
	return databaseRows(ctx, s.q, selector)
}

func (s *Service) GetDatabase(ctx context.Context, id Identity, env string, databaseID int64) (LogicalDatabase, error) {
	if err := requireDatabaseRead(id); err != nil {
		return LogicalDatabase{}, err
	}
	if databaseID <= 0 {
		return LogicalDatabase{}, Invalid("expected a positive database ID")
	}
	selector, err := databaseSelector(id, env, databaseID)
	if err != nil {
		return LogicalDatabase{}, err
	}
	rows, err := databaseRows(ctx, s.q, selector)
	if err != nil {
		return LogicalDatabase{}, err
	}
	return rows[0], nil
}

func (s *Service) ListDBLinks(ctx context.Context, id Identity, ref string) ([]DBLink, error) {
	if err := requireDatabaseRead(id); err != nil {
		return nil, err
	}
	selector, err := parseAppRef(id.OrgID, ref)
	if err != nil {
		return nil, err
	}
	return s.dbLinks(ctx, db.AgentDBLinksParams(selector))
}

func (s *Service) dbLinks(ctx context.Context, selector db.AgentDBLinksParams) ([]DBLink, error) {
	rows, err := s.q.AgentDBLinks(ctx, selector)
	if err != nil {
		return nil, runtimeError(err)
	}
	if len(rows) == 0 {
		return nil, NotFound("application not found")
	}
	if rows[0].AppID != rows[len(rows)-1].AppID {
		return nil, Invalid("ambiguous application path; use the numeric application id")
	}
	out := []DBLink{}
	for _, r := range rows {
		if r.LinkID == nil {
			continue
		}
		if r.ServerID == nil {
			return nil, NotFound("database link not found")
		}
		l := DBLink{LinkID: *r.LinkID, Var: *r.VarName, Field: *r.Field, Scheme: *r.Scheme, ServerID: *r.ServerID, Server: *r.ServerName}
		if r.LogicalDatabaseID != nil {
			l.Kind, l.TargetID, l.Target = "database", *r.LogicalDatabaseID, *r.DatabaseName
		} else {
			l.Kind, l.TargetID, l.Target = "server", l.ServerID, l.Server
		}
		out = append(out, l)
	}
	return out, nil
}
