package api

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/dbservice/drivers"
	"github.com/proshik/krill/internal/docker"
)

const dbInstancePage = 100

type DBInstanceSummary struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Engine    string `json:"engine"`
	Version   string `json:"version"`
	Placement string `json:"placement"`
	State     string `json:"state"`
}

type DBInstanceConsumer struct {
	Kind          string `json:"kind"`
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	ProjectID     int64  `json:"project_id"`
	EnvironmentID int64  `json:"environment_id"`
}

type DBInstanceDetail struct {
	DBInstanceSummary
	Consumers          []DBInstanceConsumer `json:"consumers"`
	ConsumersTruncated bool                 `json:"consumers_truncated"`
}

type DBInstancePlacement struct {
	Kind               string   `json:"kind"`
	ConfiguredNodeID   string   `json:"configured_node_id,omitempty"`
	ConfiguredHostname string   `json:"configured_hostname,omitempty"`
	ObservedNodeIDs    []string `json:"observed_node_ids"`
	Observation        string   `json:"observation"`
}

func CheckDBInstanceAccess(id Identity, operator bool) error {
	if !id.Level.Valid() || id.OrgID <= 0 || id.UserID <= 0 {
		return Forbidden("organization membership required")
	}
	if operator && !id.CanOperateLink() {
		return Forbidden("live operator rights required")
	}
	return nil
}

func (s *Service) dbInstanceRow(ctx context.Context, id Identity, n int64) (db.AgentDBInstancesRow, error) {
	if n <= 0 {
		return db.AgentDBInstancesRow{}, Invalid("expected a positive instance ID")
	}
	rows, err := s.q.AgentDBInstances(ctx, db.AgentDBInstancesParams{OrgID: id.OrgID, InstanceID: n})
	if err != nil {
		return db.AgentDBInstancesRow{}, Unavailable("database instance inventory unavailable")
	}
	if len(rows) != 1 {
		return db.AgentDBInstancesRow{}, NotFound("database instance not found")
	}
	return rows[0], nil
}

func dbInstanceSummary(row db.AgentDBInstancesRow, state docker.ServiceState, observed bool) DBInstanceSummary {
	out := DBInstanceSummary{ID: row.ID, Name: row.Name, Engine: row.Engine, Version: "custom_or_unknown", Placement: "manager_default", State: "unknown"}
	if row.NodeHostname != "" {
		out.Placement = "pinned"
	}
	if _, err := drivers.Registry.Lookup(row.Engine); err != nil {
		out.Engine = "unknown"
	}
	for version, image := range dbInstanceImages[row.Engine] {
		if row.Image == image {
			out.Version = version
			break
		}
	}
	switch {
	case row.Status == "migrating":
		out.State = "busy"
	case !observed:
	case !state.Found:
		out.State = "not_deployed"
	case state.Global || state.Failed > 0 || state.Desired > 1:
		out.State = "degraded"
	case state.Desired == 0:
		out.State = "stopping_or_stopped"
	case state.Running == 1:
		out.State = "running"
	default:
		out.State = "starting"
	}
	return out
}

func (s *Service) ListDBInstances(ctx context.Context, id Identity, after int64) ([]DBInstanceSummary, error) {
	if err := CheckDBInstanceAccess(id, false); err != nil {
		return nil, err
	}
	if after < 0 {
		return nil, Invalid("expected a nonnegative after ID")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := s.q.AgentDBInstances(ctx, db.AgentDBInstancesParams{OrgID: id.OrgID, AfterID: after})
	if err != nil {
		return nil, Unavailable("database instance inventory unavailable")
	}
	rows = rows[:min(dbInstancePage, len(rows))]
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.AppName)
	}
	var states map[string]docker.ServiceState
	var observed bool
	if s.engine != nil && len(names) != 0 {
		states, err = s.engine.ServiceStates(ctx, names)
		observed = err == nil
	}
	out := make([]DBInstanceSummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, dbInstanceSummary(row, states[row.AppName], observed))
	}
	return out, nil
}

func (s *Service) GetDBInstance(ctx context.Context, id Identity, n int64) (DBInstanceDetail, error) {
	var out DBInstanceDetail
	if err := CheckDBInstanceAccess(id, false); err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	row, err := s.dbInstanceRow(ctx, id, n)
	if err != nil {
		return out, err
	}
	consumers, err := s.q.AgentDBInstanceConsumers(ctx, db.AgentDBInstanceConsumersParams{OrgID: id.OrgID, InstanceID: n})
	if err != nil {
		return out, Unavailable("database instance consumers unavailable")
	}
	var state docker.ServiceState
	var observed bool
	if s.engine != nil {
		state, err = s.engine.ServiceState(ctx, row.AppName)
		observed = err == nil
	}
	out.DBInstanceSummary = dbInstanceSummary(row, state, observed)
	out.Consumers = make([]DBInstanceConsumer, 0, min(dbInstancePage, len(consumers)))
	out.ConsumersTruncated = len(consumers) > dbInstancePage
	for _, c := range consumers[:min(dbInstancePage, len(consumers))] {
		out.Consumers = append(out.Consumers, DBInstanceConsumer{c.Kind, c.ID, c.Name, c.ProjectID, c.EnvID})
	}
	return out, nil
}

func (s *Service) DBInstancePlacement(ctx context.Context, id Identity, n int64) (DBInstancePlacement, error) {
	var out DBInstancePlacement
	if err := CheckDBInstanceAccess(id, true); err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	row, err := s.dbInstanceRow(ctx, id, n)
	if err != nil {
		return out, err
	}
	out.Kind = dbInstanceSummary(row, docker.ServiceState{}, false).Placement
	out.ConfiguredHostname = row.NodeHostname
	if pin, err := s.q.GetDBInstanceAssignment(ctx, n); err == nil && pin.Hostname == row.NodeHostname {
		out.ConfiguredNodeID = pin.NodeID
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, Unavailable("database instance placement unavailable")
	}
	out.Observation = "unavailable"
	out.ObservedNodeIDs = []string{}
	if s.engine == nil {
		return out, nil
	}
	tasks, err := s.engine.ServiceTasks(ctx, row.AppName)
	if err != nil {
		return out, nil
	}
	out.Observation = "no_sample"
	for _, t := range tasks {
		if t.State == "running" && t.NodeID != "" && !strings.Contains(t.NodeID, "\x00") {
			out.ObservedNodeIDs = append(out.ObservedNodeIDs, t.NodeID)
			out.Observation = "observed"
			if len(out.ObservedNodeIDs) == 4 {
				break
			}
		}
	}
	return out, nil
}
