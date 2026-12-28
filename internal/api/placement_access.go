package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
)

func (s *Service) AppPlacement(ctx context.Context, id Identity, ref string, raw []byte) (PlacementResult, error) {
	if err := CheckRuntimeAccess(id, "placement"); err != nil {
		return PlacementResult{}, err
	}
	if ref == "" && (len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, map[string]any{"app": &ref})) {
		return PlacementResult{}, Invalid("expected an application reference")
	}
	return s.conditionalSettings(ctx, id, ref, "placement", runtimeChange{})
}

func (s *Service) SavePlacement(ctx context.Context, id Identity, ref string, raw []byte) (PlacementResult, error) {
	if err := CheckRuntimeAccess(id, "placement"); err != nil {
		return PlacementResult{}, err
	}
	var change PlacementChange
	var expected string
	fields := map[string]any{"mode": &change.Mode, "node_ids": &change.NodeIDs, "expected_revision": &expected}
	if ref == "" {
		fields["app"] = &ref
	}
	if len(raw) > RuntimeBodyLimit || !validRuntimeUnicode(raw) || !exactObject(raw, fields) || len(fields) != 0 || expected == "" {
		return PlacementResult{}, Invalid("expected mode, node_ids and expected_revision from placement")
	}
	return s.conditionalSettings(ctx, id, ref, "placement", runtimeChange{expected: expected, placement: &change})
}

func (out *PlacementResult) loadSelection(app db.Application, nodes PlacementNodes) {
	out.Mode = app.PlacementMode
	out.NodeIDs = []string{}
	if app.PlacementNodes != "" {
		out.NodeIDs = strings.Split(app.PlacementNodes, ",")
	}
	out.EligibleNodeIDs = make([]string, 0, len(nodes.Eligible))
	for _, n := range nodes.Eligible {
		out.EligibleNodeIDs = append(out.EligibleNodeIDs, n.ID)
	}
	slices.Sort(out.EligibleNodeIDs)
}

func (out *PlacementResult) readRevision(ctx context.Context, tx pgx.Tx) error {
	rev, err := runtimeRevision(ctx, tx, out.ID)
	if err != nil {
		return err
	}
	// Placement binds even an empty eligible set; other drafts use config.revision.
	if out.EligibleNodeIDs != nil {
		sum := sha256.Sum256([]byte(rev + "\x00" + strings.Join(out.EligibleNodeIDs, "\x00")))
		rev = hex.EncodeToString(sum[:])
	}
	out.Revision = rev
	return nil
}
