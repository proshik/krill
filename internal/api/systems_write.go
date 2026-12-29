package api

import (
	"context"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
)

type SystemChangeResult struct {
	SystemID int64  `json:"system_id"`
	Revision string `json:"revision"`
	Changed  bool   `json:"changed"`
}

type systemChange struct {
	env, system, app, source int64
	name, revision           string
	confirm                  bool
}

func decodeSystemChange(action string, raw []byte) (systemChange, error) {
	var in systemChange
	fields := map[string]any{"environment_id": &in.env, "expected_revision": &in.revision}
	switch action {
	case "create":
		fields["name"] = &in.name
	case "rename":
		fields["name"] = &in.name
		fields["system_id"] = &in.system
	case "add", "remove", "move":
		fields["system_id"] = &in.system
		fields["application_id"] = &in.app
		if action == "move" {
			fields["source_system_id"] = &in.source
		}
	case "delete":
		fields["system_id"] = &in.system
		fields["confirm"] = &in.confirm
	default:
		return in, Invalid("unknown system action")
	}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || len(fields) != 0 || in.env <= 0 || len(in.revision) != 64 {
		return in, Invalid("expected valid system action fields and revision")
	}
	if _, err := hex.DecodeString(in.revision); err != nil || (action != "create" && in.system <= 0) {
		return in, Invalid("expected valid system ID and revision")
	}
	switch action {
	case "create", "rename":
		in.name = strings.TrimSpace(in.name)
		if in.name == "" || len(in.name) > 80 || strings.ContainsRune(in.name, 0) {
			return in, Invalid("system name must contain 1 to 80 bytes")
		}
	case "add", "remove", "move":
		if in.app <= 0 || (action == "move" && (in.source <= 0 || in.source == in.system)) {
			return in, Invalid("expected application and distinct source and target for a move")
		}
	case "delete":
		if !in.confirm {
			return in, Invalid("system deletion requires confirm: true")
		}
	}
	return in, nil
}

func (s *Service) ChangeSystems(ctx context.Context, id Identity, action string, raw []byte) (SystemChangeResult, error) {
	var out SystemChangeResult
	if err := CheckSystemsAccess(id, action); err != nil {
		return out, err
	}
	// Mutations never use a read gate, even for calls outside the adapters.
	if !id.CanOperateLink() {
		return out, Forbidden("live operator rights required")
	}
	in, err := decodeSystemChange(action, raw)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	release, err := s.LockResourceWrite(ctx)
	if err != nil {
		return out, systemsError(err)
	}
	defer release()
	err = s.envTx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if err := lockRuntimeGrant(ctx, tx, id); err != nil {
			return err
		}
		q := s.q.WithTx(tx)
		lockErr := LockGrouping(ctx, q, id.OrgID, 0, in.env)
		if err := lockRuntimeGrant(ctx, tx, id); err != nil {
			return err
		}
		if lockErr != nil {
			return lockErr
		}
		before, err := readSystemSnapshot(ctx, q, id.OrgID, in.env)
		if err != nil {
			return err
		}
		var current int64
		targetFound, sourceFound := in.system == 0, in.source == 0
		for _, g := range before.Groups {
			targetFound = targetFound || g.ID == in.system
			sourceFound = sourceFound || g.ID == in.source
			if in.app != 0 && slices.Contains(g.AppIDs, in.app) {
				current = g.ID
			}
		}
		if !targetFound || !sourceFound || (in.app != 0 && !slices.Contains(before.ApplicationIDs, in.app)) {
			return NotFound("system target not found")
		}
		if before.Revision != in.revision {
			return Conflict("system grouping changed; read it again")
		}
		if err := lockRuntimeGrant(ctx, tx, id); err != nil {
			return err
		}
		out.SystemID = in.system
		out.Revision = before.Revision
		switch action {
		case "create":
			for _, g := range before.Groups {
				if g.Name == in.name {
					out.SystemID = g.ID
					return nil
				}
			}
			var row db.System
			row, err = q.CreateSystem(ctx, db.CreateSystemParams{EnvironmentID: in.env, Name: in.name})
			out.SystemID = row.ID
		case "rename":
			for _, g := range before.Groups {
				if g.ID == in.system && g.Name == in.name {
					return nil
				}
			}
			err = q.RenameSystem(ctx, db.RenameSystemParams{ID: in.system, Name: in.name})
		case "add", "move":
			if action == "add" && current == in.system {
				return nil
			}
			if current != in.source {
				return Conflict("application is not in the expected system")
			}
			err = q.SetAppSystem(ctx, db.SetAppSystemParams{ApplicationID: in.app, SystemID: in.system})
		case "remove":
			if current == 0 {
				return nil
			}
			if current != in.system {
				return Conflict("application is not in the expected system")
			}
			err = q.RemoveSystemMembership(ctx, db.RemoveSystemMembershipParams{ApplicationID: in.app, SystemID: in.system})
		case "delete":
			err = q.DeleteSystem(ctx, in.system)
		}
		if err != nil {
			return err
		}
		after, err := readSystemSnapshot(ctx, q, id.OrgID, in.env)
		if err != nil {
			return err
		}
		if err := lockRuntimeGrant(ctx, tx, id); err != nil {
			return err
		}
		out.Revision, out.Changed = after.Revision, true
		return nil
	})
	if err != nil {
		return SystemChangeResult{}, systemsError(err)
	}
	return out, nil
}
