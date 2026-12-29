package api

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/docker"
	"github.com/proshik/krill/internal/metrics"
)

type MonitoringInput struct {
	Range *string `json:"range,omitempty" jsonschema:"Include history for 1h, 6h or 24h. Omit for summary only."`
}

func DecodeMonitoringInput(raw []byte) (MonitoringInput, error) {
	var in MonitoringInput
	if len(raw) != 0 && !exactObject(raw, map[string]any{"range": &in.Range}) {
		return MonitoringInput{}, Invalid("expected only an optional range")
	}
	return in, nil
}

type MonitoringReport struct {
	Scope       string            `json:"scope"`
	AsOf        time.Time         `json:"as_of"`
	FreshSince  time.Time         `json:"fresh_since"`
	Range       string            `json:"range,omitempty"`
	Start       *time.Time        `json:"start,omitempty"`
	BucketCount int               `json:"bucket_count,omitempty"`
	Nodes       []*MonitoringNode `json:"nodes"`
}

type MonitoringNode struct {
	Node              string     `json:"node"`
	Listed            bool       `json:"listed"`
	Stale             bool       `json:"stale"`
	NCPU              *int       `json:"ncpu"`
	MemoryTotalBytes  *int64     `json:"memory_total_bytes"`
	CapacitySampledAt *time.Time `json:"capacity_sampled_at"`
	CPUNodePct        *float64   `json:"cpu_node_pct"`
	MonitoringSeries
	Groups map[string]*MonitoringSeries `json:"groups"`
}

type MonitoringSeries struct {
	LastSampleAt *time.Time         `json:"last_sample_at"`
	Current      *MonitoringUsage   `json:"current"`
	History      []*MonitoringUsage `json:"history,omitempty"`
}

type MonitoringUsage struct {
	CPUCorePct  float64 `json:"cpu_core_pct"`
	MemoryBytes float64 `json:"memory_bytes"`
}

func (s *MonitoringSeries) add(at time.Time, bucket int, cpu, mem float64) {
	if s.LastSampleAt == nil || at.After(*s.LastSampleAt) {
		s.LastSampleAt = new(at.UTC())
	}
	point := &s.Current
	if bucket >= 0 {
		point = &s.History[bucket]
	}
	if *point == nil {
		*point = &MonitoringUsage{}
	}
	(*point).CPUCorePct += cpu
	(*point).MemoryBytes += mem
}

// Bound both the dense result and the intermediate component rows. A partial
// sum would silently understate usage, so never return a truncated report.
const (
	maxMonitoringNodes = 64
	maxMonitoringRows  = 100000
)

func (s *Service) Monitoring(ctx context.Context, id Identity, in MonitoringInput) (MonitoringReport, error) {
	if !id.CanOperateLink() {
		return MonitoringReport{}, Forbidden("monitoring requires an operator token and live organization and instance admin rights")
	}
	var span time.Duration
	if in.Range != nil {
		switch *in.Range {
		case "1h", "6h", "24h":
			span, _ = time.ParseDuration(*in.Range)
		default:
			return MonitoringReport{}, Invalid("range must be 1h, 6h or 24h")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var report MonitoringReport
	// A common time cutoff alone cannot exclude late commits or a capacity
	// update made between the snapshot and the history query.
	err := s.envTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		report, err = s.readMonitoring(ctx, db.New(tx), span, in.Range)
		return err
	})
	if err != nil {
		return MonitoringReport{}, err
	}
	return report, nil
}

func (s *Service) readMonitoring(ctx context.Context, q *db.Queries, span time.Duration, window *string) (MonitoringReport, error) {
	inv, err := q.MonitoringInventory(ctx)
	if err != nil {
		return MonitoringReport{}, err
	}
	if slices.Contains(inv.Workers, controlPlaneNode) {
		return MonitoringReport{}, Conflict("worker name control-plane makes cluster samples ambiguous")
	}
	end := inv.AsOf.UTC()
	r := MonitoringReport{Scope: "cluster", AsOf: end, FreshSince: end.Add(-metrics.Freshness(s.samplerInterval()))}
	if span > 0 {
		r.Range, r.Start = *window, new(end.Add(-span))
		r.BucketCount = metrics.BucketCount(span, s.metricsInterval)
	}
	caps, err := metrics.NewDBStore(q).ListCapacity(ctx)
	if err != nil {
		return MonitoringReport{}, err
	}
	latest, err := q.MonitoringLatest(ctx, db.MonitoringLatestParams{FreshSince: r.FreshSince, AsOf: end, RowLimit: maxMonitoringRows + 1})
	if err != nil {
		return MonitoringReport{}, err
	}
	if len(latest) > maxMonitoringRows {
		return MonitoringReport{}, Unavailable("monitoring snapshot exceeds the component limit")
	}
	var history []db.MonitoringBucketsRow
	if r.Start != nil {
		history, err = q.MonitoringBuckets(ctx, db.MonitoringBucketsParams{
			StartAt: *r.Start, AsOf: end, Buckets: int32(r.BucketCount), RowLimit: maxMonitoringRows + 1,
		})
		if err != nil {
			return MonitoringReport{}, err
		}
		if len(history) > maxMonitoringRows {
			return MonitoringReport{}, Unavailable("monitoring history exceeds the component bucket limit")
		}
	}
	self := ""
	if s.selfComponentFn != nil {
		self = s.selfComponentFn()
	}
	return r.aggregate(inv, caps, latest, history, self)
}

func (r MonitoringReport) aggregate(inv db.MonitoringInventoryRow, caps []metrics.NodeCapacity, latest []db.MonitoringLatestRow, history []db.MonitoringBucketsRow, self string) (MonitoringReport, error) {
	apps, dbs := map[string]metrics.Labeled{}, map[string]metrics.Labeled{}
	for _, id := range inv.AppIds {
		apps[docker.ServiceName(id)] = metrics.Labeled{}
	}
	for _, key := range inv.DbKeys {
		dbs[key] = metrics.Labeled{}
	}
	nodes := map[string]*MonitoringNode{}
	node := func(key string) *MonitoringNode {
		if n := nodes[key]; n != nil {
			return n
		}
		n := &MonitoringNode{Node: key, Groups: map[string]*MonitoringSeries{}}
		nodes[key] = n
		return n
	}
	node(controlPlaneNode).Listed = true
	for _, name := range inv.Workers {
		node(name).Listed = true
	}
	for _, c := range caps {
		n := node(c.Node)
		n.CapacitySampledAt = new(c.SampledAt.UTC())
		if c.NCPU > 0 {
			n.NCPU = &c.NCPU
		}
		if c.MemTotal > 0 {
			n.MemoryTotalBytes = &c.MemTotal
		}
	}
	for _, v := range latest {
		node(v.Node)
	}
	for _, v := range history {
		node(v.Node)
	}
	if len(nodes) > maxMonitoringNodes {
		return MonitoringReport{}, Unavailable("monitoring exceeds the node limit")
	}
	for _, n := range nodes {
		n.History = make([]*MonitoringUsage, r.BucketCount)
	}
	add := func(name, component string, at time.Time, bucket int, cpu, mem float64) {
		n := nodes[name]
		group, _ := metrics.Classify(component, name == controlPlaneNode && self != "" && component == self, apps, dbs)
		g := n.Groups[group]
		if g == nil {
			g = &MonitoringSeries{History: make([]*MonitoringUsage, r.BucketCount)}
			n.Groups[group] = g
		}
		n.add(at, bucket, cpu, mem)
		g.add(at, bucket, cpu, mem)
	}
	for _, v := range latest {
		add(v.Node, v.Component, v.Ts, -1, float64(v.CpuPct), float64(v.MemBytes))
	}
	for _, v := range history {
		add(v.Node, v.Component, v.LastSampleAt, int(v.Bucket), v.CpuPct, v.MemBytes)
	}
	for _, key := range slices.Sorted(maps.Keys(nodes)) {
		n := nodes[key]
		n.Stale = n.Current == nil
		if !n.Stale && n.NCPU != nil {
			n.CPUNodePct = new(n.Current.CPUCorePct / float64(*n.NCPU))
		}
		r.Nodes = append(r.Nodes, n)
	}
	return r, nil
}
