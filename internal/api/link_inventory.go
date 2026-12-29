package api

import (
	"context"
	"errors"
	"log/slog"

	"github.com/proshik/krill/internal/link"
)

type LinkInventory link.SessionInventory

func (s *Service) LinkInventory(ctx context.Context, id Identity) (LinkInventory, error) {
	if err := s.requireLinkOperator(id); err != nil {
		return LinkInventory{}, err
	}
	inventory, err := s.link.SessionInventory(ctx, id.OrgID, id.UserID)
	if err != nil {
		reason := "snapshot_failed"
		switch {
		case errors.Is(err, link.ErrInventoryBusy):
			reason = "busy"
		case errors.Is(err, link.ErrWrongRole):
			reason = "role_mismatch"
		case errors.Is(err, context.DeadlineExceeded):
			reason = "timeout"
		}
		slog.WarnContext(ctx, "cannot read Link inventory", "reason", reason)
		return LinkInventory{}, Unavailable("Link inventory unavailable")
	}
	if inventory.Role == link.RoleClient {
		inventory.Requirements.Rollback = "unknown"
		if s.egressGate != nil {
			err := s.egressGate(ctx)
			if err == nil {
				inventory.Requirements.Rollback = "met"
			} else if r, ok := errors.AsType[*link.RollbackRefusal](err); ok && r.Prev != "" {
				inventory.Requirements.Rollback = "older"
			}
		}
	}
	return LinkInventory(inventory), nil
}
