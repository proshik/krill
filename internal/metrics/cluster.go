package metrics

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/proshik/krill/internal/docker"
)

func Freshness(interval time.Duration) time.Duration {
	return max(2*time.Minute, 3*interval)
}

// BucketCount keeps adjacent chart points about two samples apart, so gaps
// between sparse samples do not hide the entire line.
func BucketCount(span, interval time.Duration) int {
	if interval <= 0 {
		return 240
	}
	return min(240, max(12, int(span/interval/2)))
}

// NodeStatsSource collects stats + capacity from one node's docker daemon.
type NodeStatsSource interface {
	ListContainerStats(ctx context.Context) ([]docker.ContainerStat, error)
	NodeInfo(ctx context.Context) (docker.NodeInfo, error)
}

// Worker is one worker node to sample. Connect opens a fresh stats source
// (e.g. an SSH-tunnelled docker client) and returns it plus a cleanup func.
type Worker struct {
	Name    string
	Connect func(ctx context.Context) (src NodeStatsSource, closer func() error, err error)
}

// WorkerLister returns the workers to sample this tick.
type WorkerLister func(ctx context.Context) ([]Worker, error)

// NodeSample is one node's collected stats + capacity for a tick.
type NodeSample struct {
	Node       string
	Containers []docker.ContainerStat
	Capacity   docker.NodeInfo
	OK         bool
	// CapacityOK distinguishes "capacity is genuinely zero" from "we could not
	// read it". Persisting an unread capacity would overwrite good NCPU/MemTotal
	// with zeros, and the dashboard would divide memory use by zero.
	CapacityOK bool
	// Disks is the node's disk snapshot, taken only on ticks that ask for one;
	// DisksOK tells a snapshot that was taken apart from one that was not (or
	// failed), so a missing snapshot never reads as "no filesystems".
	Disks   []DiskUsage
	DisksOK bool
}

// ClusterSource samples the control-plane node plus every worker each tick.
type ClusterSource struct {
	localName string
	local     NodeStatsSource
	workers   WorkerLister
	timeout   time.Duration
	log       *slog.Logger
}

// NewClusterSource creates a ClusterSource. If timeout <= 0, defaults to 10s.
func NewClusterSource(localName string, local NodeStatsSource, workers WorkerLister, timeout time.Duration) *ClusterSource {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &ClusterSource{localName: localName, local: local, workers: workers, timeout: timeout, log: slog.Default()}
}

// SampleAll samples the local node first, then all workers concurrently.
// Each worker runs under its own per-node timeout; a failing worker yields
// NodeSample{Node, OK:false} and never aborts others.
//
// complete reports whether the returned set covers every node in the cluster.
// It is false when the worker list itself could not be read — the samples are
// still usable, but callers must not treat missing nodes as removed.
func (c *ClusterSource) SampleAll(ctx context.Context) (samples []NodeSample, complete bool) {
	return c.Sample(ctx, false)
}

// Sample is SampleAll that also takes each node's disk snapshot when disks is
// set (and the node's source can report one, see DiskSource).
func (c *ClusterSource) Sample(ctx context.Context, disks bool) (samples []NodeSample, complete bool) {
	lctx, lcancel := context.WithTimeout(ctx, c.timeout)
	out := []NodeSample{c.sampleOne(lctx, c.localName, c.local, disks)}
	lcancel()

	workers, err := c.workers(ctx)
	if err != nil {
		c.log.Warn("metrics: list workers failed", "err", err)
		return out, false
	}

	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, w := range workers {
		wg.Add(1)
		go func(w Worker) {
			defer wg.Done()

			wctx, cancel := context.WithTimeout(ctx, c.timeout)
			defer cancel()

			src, closer, cerr := w.Connect(wctx)
			if cerr != nil {
				c.log.Warn("metrics: worker connect failed", "node", w.Name, "err", cerr)
				mu.Lock()
				out = append(out, NodeSample{Node: w.Name})
				mu.Unlock()
				return
			}
			defer func() {
				if closer != nil {
					_ = closer()
				}
			}()

			s := c.sampleOne(wctx, w.Name, src, disks)
			mu.Lock()
			out = append(out, s)
			mu.Unlock()
		}(w)
	}

	wg.Wait()
	return out, true
}

// sampleOne collects stats + capacity (and, when asked, disks) from one node.
// On a stats error it returns OK=false.
func (c *ClusterSource) sampleOne(ctx context.Context, name string, src NodeStatsSource, disks bool) NodeSample {
	stats, err := src.ListContainerStats(ctx)
	if err != nil {
		c.log.Warn("metrics: node stats failed", "node", name, "err", err)
		return NodeSample{Node: name}
	}
	out := NodeSample{Node: name, Containers: stats, OK: true}
	info, err := src.NodeInfo(ctx)
	if err != nil {
		c.log.Warn("metrics: node info failed", "node", name, "err", err)
		// Still report containers, but mark the capacity unknown so the stored
		// NCPU/MemTotal are left as they are rather than zeroed.
	} else {
		out.Capacity, out.CapacityOK = info, true
	}
	if disks {
		if ds, ok := src.(DiskSource); ok {
			d, derr := ds.DiskUsage(ctx, diskPaths(info.DockerRootDir))
			if derr != nil {
				c.log.Warn("metrics: node disk usage failed", "node", name, "err", derr)
			} else {
				out.Disks, out.DisksOK = d, true
			}
		}
	}
	return out
}
