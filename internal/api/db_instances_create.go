package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/dbservice"
	"github.com/proshik/krill/internal/dbservice/drivers"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/secret"
)

var dbInstanceImages = map[string]map[string]string{
	"postgres":  {"17": "postgres:17"},
	"redis":     {"7": "redis:7", "7-alpine": "redis:7-alpine"},
	"valkey":    {"8.1.4": "valkey/valkey:8.1.4"},
	"dragonfly": {"v1.29.0": "docker.dragonflydb.io/dragonflydb/dragonfly:v1.29.0"},
	"minio":     {"RELEASE.2026-10-26T00-00-00Z": drivers.MinIOImage},
}

type DBInstanceCreateInput struct {
	Name      string `json:"name"`
	Engine    string `json:"engine"`
	Version   string `json:"version"`
	Placement string `json:"placement"`
	NodeID    string `json:"node_id,omitempty"`
	Confirm   bool   `json:"confirm"`
}

func decodeDBInstanceCreate(raw []byte) (DBInstanceCreateInput, error) {
	var in DBInstanceCreateInput
	fields := map[string]any{"name": &in.Name, "engine": &in.Engine, "version": &in.Version, "placement": &in.Placement, "node_id": &in.NodeID, "confirm": &in.Confirm}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || !in.Confirm {
		return in, Invalid("expected name, engine, version, placement and confirm:true")
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 128 || (in.Placement != "manager" && in.Placement != "node") || (in.Placement == "node") != (in.NodeID != "") || len(in.NodeID) > 64 {
		return in, Invalid("expected a name and either manager or node with node_id")
	}
	return in, nil
}

func dbInstanceGrant(ctx context.Context, tx pgx.Tx, id Identity) error {
	if err := lockRuntimeGrant(ctx, tx, id); err != nil {
		var apiErr *Error
		if errors.As(err, &apiErr) {
			return Forbidden("live database instance access required")
		}
		return err
	}
	return nil
}

func dbInstanceError(err error) error {
	if err == nil {
		return nil
	}
	var a *Error
	if errors.As(err, &a) {
		return a
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return Conflict("database instance already exists")
	}
	return Unavailable("database instance operation unavailable")
}

func selectDBInstanceNode(nodes []docker.SwarmNode, in DBInstanceCreateInput) (docker.SwarmNode, error) {
	var picked docker.SwarmNode
	matches := 0
	for _, n := range nodes {
		if (in.Placement == "manager" && n.Role == "manager") || (in.Placement == "node" && n.ID == in.NodeID) {
			picked = n
			matches++
		}
	}
	if matches != 1 || picked.ID == "" || picked.Hostname == "" || picked.State != "ready" || picked.Availability != "active" {
		return docker.SwarmNode{}, Conflict("database instance node unavailable or ambiguous")
	}
	for _, n := range nodes {
		if n.ID != picked.ID && n.Hostname == picked.Hostname {
			return docker.SwarmNode{}, Conflict("database instance node unavailable or ambiguous")
		}
	}
	return picked, nil
}

func (s *Service) CreateDBInstance(ctx context.Context, id Identity, raw []byte) (DBInstanceSummary, bool, error) {
	var out DBInstanceSummary
	if err := CheckDBInstanceAccess(id, true); err != nil {
		return out, false, err
	}
	in, err := decodeDBInstanceCreate(raw)
	if err != nil {
		return out, false, err
	}
	image := dbInstanceImages[in.Engine][in.Version]
	driver, lookupErr := drivers.Registry.Lookup(in.Engine)
	if image == "" || lookupErr != nil {
		return out, false, Invalid("unsupported database engine or version")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	release, err := s.LockResourceWrite(ctx)
	if err != nil {
		return out, false, err
	}
	defer release()
	var row db.DbInstance
	var created bool
	find := func(q *db.Queries) error {
		var err error
		row, err = q.AgentFindDBInstanceByName(ctx, db.AgentFindDBInstanceByNameParams{OrganizationID: id.OrgID, Name: in.Name})
		if err != nil {
			return err
		}
		pin, err := q.GetDBInstanceAssignment(ctx, row.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return Conflict("database instance name has different settings")
		}
		if err != nil {
			return err
		}
		if row.ExternalPort != nil || row.ConsoleExternalPort != nil || row.Engine != in.Engine || row.Image != image || pin.Image != image || pin.Hostname != row.NodeHostname || pin.Selection != in.Placement || (in.NodeID != "" && pin.NodeID != in.NodeID) {
			return Conflict("database instance name has different settings")
		}
		return nil
	}
	err = s.envTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := dbInstanceGrant(ctx, tx, id); err != nil {
			return err
		}
		return find(db.New(tx))
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if s.engine == nil {
			return out, false, Unavailable("database instance node inventory unavailable")
		}
		nodes, err := s.engine.Nodes(ctx)
		if err != nil {
			return out, false, Unavailable("database instance node inventory unavailable")
		}
		node, err := selectDBInstanceNode(nodes, in)
		if err != nil {
			return out, false, err
		}
		user := driver.SuperuserName()
		if in.Engine == "minio" {
			user = "krillroot"
		}
		password := secret.Enc(hex.EncodeToString(randBytes()))
		if !strings.HasPrefix(password, "enc:v1:") {
			return out, false, Unavailable("database credentials could not be stored")
		}
		err = s.envTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
			if err := dbInstanceGrant(ctx, tx, id); err != nil {
				return err
			}
			q := db.New(tx)
			var err error
			row, err = q.AgentCreateDBInstance(ctx, db.AgentCreateDBInstanceParams{OrganizationID: id.OrgID, Engine: in.Engine, Name: in.Name, AppName: dbservice.GenerateAppName(in.Engine, in.Name), Image: image, Superuser: user, SuperuserPassword: password, NodeHostname: node.Hostname})
			if errors.Is(err, pgx.ErrNoRows) {
				return find(q)
			}
			if err != nil {
				return err
			}
			created = true
			if err := q.CreateDBInstanceAssignment(ctx, db.CreateDBInstanceAssignmentParams{InstanceID: row.ID, NodeID: node.ID, Hostname: node.Hostname, Selection: in.Placement, Image: image}); err != nil {
				return err
			}
			return dbInstanceGrant(ctx, tx, id)
		})
		if err != nil {
			return out, false, dbInstanceError(err)
		}
	} else if err != nil {
		return out, false, dbInstanceError(err)
	}
	return dbInstanceSummary(db.AgentDBInstancesRow{ID: row.ID, Name: row.Name, Engine: row.Engine, Image: row.Image, NodeHostname: row.NodeHostname, Status: row.Status}, docker.ServiceState{}, false), created, nil
}

func randBytes() []byte {
	var b [24]byte
	rand.Read(b[:])
	return b[:]
}
