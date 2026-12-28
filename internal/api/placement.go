package api

import (
	"context"
	"fmt"
	"slices"
	"strings"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/deploy"
	"github.com/proshik/krill/internal/docker"
)

type PlacementChange struct {
	Mode    string   `json:"mode"`
	NodeIDs []string `json:"node_ids"`
}

type PlacementResult struct {
	RuntimeSaved
	PlacementChange
	EligibleNodeIDs []string         `json:"eligible_node_ids"`
	LabelSync       *PlacementLabels `json:"label_sync,omitempty"`
}

type PlacementLabels struct {
	Status  string   `json:"status"`
	Set     []string `json:"set,omitempty"`
	Cleared []string `json:"cleared,omitempty"`
	Failed  []string `json:"failed,omitempty"`
	Skipped []string `json:"skipped,omitempty"`
}

var (
	ErrPlacementMode        = Invalid("expected placement mode any, pin or global")
	ErrPlacementEmpty       = Invalid("pin and global require a non-empty node_ids array")
	ErrPlacementNode        = Conflict("selected node missing or unavailable; read placement again")
	ErrPlacementOwner       = Conflict("volume owner needs explicit placement on a multi-node cluster")
	ErrPlacementBusy        = Conflict("placement busy; read placement again")
	errPlacementUnavailable = Unavailable("Swarm node list unavailable")
)

type PlacementNodes struct {
	Eligible []docker.SwarmNode
	all      []docker.SwarmNode
}

func loadPlacementNodes(ctx context.Context, eng docker.Engine, panel bool) (PlacementNodes, error) {
	var nodes PlacementNodes
	if eng == nil && panel {
		return nodes, nil
	}
	if eng == nil {
		return nodes, errPlacementUnavailable
	}
	live, err := eng.Nodes(ctx)
	if err != nil || !panel && len(live) == 0 {
		return nodes, errPlacementUnavailable
	}
	nodes.all = live
	for _, n := range live {
		// A panel re-save must not permanently remove members under maintenance.
		if panel || n.State == "ready" && n.Availability == "active" {
			nodes.Eligible = append(nodes.Eligible, n)
		}
	}
	return nodes, nil
}

func (nodes PlacementNodes) multiNode(ctx context.Context, q *db.Queries) (bool, error) {
	if len(nodes.all) > 1 {
		return true, nil
	}
	n, err := q.CountClusterNodes(ctx)
	return n > 0, err
}

func CheckVolumePlacement(ctx context.Context, q *db.Queries, eng docker.Engine, app db.Application) error {
	if (app.PlacementMode == "pin" || app.PlacementMode == "global") && strings.TrimSpace(app.PlacementNodes) != "" {
		return nil
	}
	nodes, err := loadPlacementNodes(ctx, eng, false)
	if err != nil {
		return err
	}
	multi, err := nodes.multiNode(ctx, q)
	if err != nil {
		return err
	}
	if multi {
		return ErrPlacementOwner
	}
	return nil
}

func PanelPlacementNodes(ctx context.Context, q *db.Queries, eng docker.Engine, appID int64) (PlacementNodes, error) {
	if err := CheckResourceIngress(ctx, q, appID); err != nil {
		return PlacementNodes{}, err
	}
	return loadPlacementNodes(ctx, eng, true)
}

// Save runs under AppPlacement. Only reconcile labels after the write commits.
func (c PlacementChange) Save(ctx context.Context, q *db.Queries, dep *deploy.Deployer, appID int64, nodes PlacementNodes) error {
	// A background convergence watch outlives the deployer's placement lock.
	if dep != nil {
		ids, err := q.ListPlacementRunningIDs(ctx, appID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(ids, dep.Settling) {
			return ErrPlacementBusy
		}
	}
	switch c.Mode {
	case "any":
		if len(c.NodeIDs) != 0 {
			return Invalid("any requires node_ids: []")
		}
		multi, err := nodes.multiNode(ctx, q)
		if err != nil {
			return err
		}
		if multi {
			vols, err := q.ListVolumesByApplication(ctx, appID)
			if err != nil {
				return err
			}
			for _, v := range vols {
				if v.Owner != nil {
					return ErrPlacementOwner
				}
			}
		}
	case "pin", "global":
		if len(c.NodeIDs) == 0 {
			return ErrPlacementEmpty
		}
		eligible := nodes.eligibleSet()
		for _, id := range c.NodeIDs {
			if id == "" {
				return Invalid("expected non-empty node IDs")
			}
			ok, found := eligible[id]
			if !found {
				return ErrPlacementNode
			}
			if !ok {
				return Invalid("duplicate node ID")
			}
			eligible[id] = false
		}
	default:
		return ErrPlacementMode
	}
	return q.SetApplicationPlacement(ctx, db.SetApplicationPlacementParams{ID: appID, PlacementMode: c.Mode, PlacementNodes: strings.Join(c.NodeIDs, ",")})
}

func (nodes PlacementNodes) eligibleSet() map[string]bool {
	ids := make(map[string]bool, len(nodes.Eligible))
	for _, n := range nodes.Eligible {
		ids[n.ID] = true
	}
	return ids
}

func ReconcilePanelPlacement(ctx context.Context, eng docker.Engine, appID int64, selected []string) PlacementLabels {
	return reconcilePlacementLabels(ctx, eng, appID, selected, true)
}

// Never expand an existing service's eligible set after a failed removal.
// An acknowledged idempotent operation need not have changed the node.
func reconcilePlacementLabels(ctx context.Context, eng docker.Engine, appID int64, selected []string, panel bool) PlacementLabels {
	out := PlacementLabels{Status: "partial"}
	nodes, err := loadPlacementNodes(ctx, eng, panel)
	if err != nil || len(nodes.all) == 0 {
		out.Skipped = selected
		return out
	}
	key := fmt.Sprintf("krill.place.%d", appID)
	wanted := make(map[string]bool, len(selected))
	for _, id := range selected {
		wanted[id] = true
	}
	for _, n := range nodes.all {
		if wanted[n.ID] {
			continue
		}
		if err := eng.NodeDeleteLabel(ctx, n.ID, key); err != nil {
			out.Failed = append(out.Failed, n.ID)
		} else {
			out.Cleared = append(out.Cleared, n.ID)
		}
	}
	if len(out.Failed) > 0 {
		out.Skipped = selected
		return out
	}
	eligible := nodes.eligibleSet()
	for _, id := range selected {
		if !eligible[id] || eng.NodeSetLabel(ctx, id, key, "1") != nil {
			out.Failed = append(out.Failed, id)
		} else {
			out.Set = append(out.Set, id)
		}
	}
	if len(out.Failed) == 0 {
		out.Status = "complete"
	}
	return out
}
