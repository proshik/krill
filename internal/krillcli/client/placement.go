package client

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
)

type Placement struct {
	RuntimeSaved
	Mode            string   `json:"mode"`
	NodeIDs         []string `json:"node_ids"`
	EligibleNodeIDs []string `json:"eligible_node_ids"`
	LabelSync       *struct {
		Status  string   `json:"status"`
		Set     []string `json:"set,omitempty"`
		Cleared []string `json:"cleared,omitempty"`
		Failed  []string `json:"failed,omitempty"`
		Skipped []string `json:"skipped,omitempty"`
	} `json:"label_sync,omitempty"`
}

func (c *Client) AppPlacement(ctx context.Context, ref string) (Placement, error) {
	return c.placement(ctx, ref, http.MethodGet, nil)
}

func (c *Client) SavePlacement(ctx context.Context, ref string, raw []byte) (Placement, error) {
	return c.placement(ctx, ref, http.MethodPut, raw)
}

func (c *Client) placement(ctx context.Context, ref, method string, raw []byte) (Placement, error) {
	var out Placement
	if err := c.settingsRequest(ctx, method, ref, "placement", raw, &out); err != nil {
		return Placement{}, err
	}
	if !out.RuntimeSaved.valid(ref) || !out.validSelection(method, raw) {
		return Placement{}, errUnconfirmed
	}
	return out, nil
}

var swarmNodeID = regexp.MustCompile(`^[0-9a-z]{25}$`)

func validNodeIDs(ids []string) bool {
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !swarmNodeID.MatchString(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func (p Placement) validSelection(method string, raw []byte) bool {
	if p.NodeIDs == nil || p.EligibleNodeIDs == nil || !validNodeIDs(p.NodeIDs) || !validNodeIDs(p.EligibleNodeIDs) || !slices.IsSorted(p.EligibleNodeIDs) {
		return false
	}
	if p.Mode != "any" && p.Mode != "pin" && p.Mode != "global" || (p.Mode == "any") != (len(p.NodeIDs) == 0) {
		return false
	}
	labels := p.LabelSync
	if method == http.MethodGet {
		// Previously saved nodes may no longer be eligible.
		return labels == nil
	}
	var sent struct {
		Mode  string   `json:"mode"`
		Nodes []string `json:"node_ids"`
	}
	if labels == nil || json.Unmarshal(raw, &sent) != nil || sent.Mode != p.Mode || sent.Nodes == nil || !slices.Equal(p.NodeIDs, sent.Nodes) {
		return false
	}
	selected := make(map[string]bool, len(p.NodeIDs))
	for _, id := range p.NodeIDs {
		if _, ok := slices.BinarySearch(p.EligibleNodeIDs, id); !ok {
			return false
		}
		selected[id] = true
	}
	if !validNodeIDs(slices.Concat(labels.Set, labels.Cleared, labels.Failed, labels.Skipped)) {
		return false
	}
	for _, id := range labels.Cleared {
		if selected[id] {
			return false
		}
	}
	switch labels.Status {
	case "complete":
		return len(labels.Failed)+len(labels.Skipped) == 0 && slices.Equal(labels.Set, p.NodeIDs)
	case "partial":
		// A failed refresh or removal skips the entire selection. Otherwise
		// every selected node has exactly one set or failed acknowledgement.
		if len(labels.Skipped) > 0 || len(selected) == 0 {
			return len(labels.Set) == 0 && slices.Equal(labels.Skipped, p.NodeIDs) &&
				(len(labels.Failed) > 0 || len(labels.Cleared) == 0)
		}
		if len(labels.Failed) == 0 || len(labels.Set)+len(labels.Failed) != len(selected) {
			return false
		}
		for _, id := range slices.Concat(labels.Set, labels.Failed) {
			if !selected[id] {
				return false
			}
		}
		return true
	default:
		return false
	}
}
