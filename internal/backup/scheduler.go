package backup

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

// SchedBackup is the minimal info the scheduler needs.
type SchedBackup struct {
	ID         int64
	Schedule   string
	Generation int64
}

type scheduledPolicyKey struct{}

// SchedStore lists the enabled backups to schedule.
type SchedStore interface {
	ListEnabledBackups(ctx context.Context) ([]SchedBackup, error)
}

// RunFunc runs a backup by id.
type RunFunc func(ctx context.Context, backupID int64)

// Scheduler runs enabled backups on their cron schedules.
type Scheduler struct {
	store SchedStore
	run   RunFunc
	// reloadMu serializes whole Reloads, the read included: a Reload that
	// read older settings must not swap after one that read newer ones.
	reloadMu sync.Mutex
	mu       sync.Mutex
	cron     *cron.Cron
	stopped  bool // set by Stop: a later Reload must not resurrect the scheduler
}

func NewScheduler(store SchedStore, run RunFunc) *Scheduler {
	return &Scheduler{store: store, run: run}
}

// Reload rebuilds the schedule from enabled backups; empty (on-demand) schedules and invalid cron exprs are skipped.
func (s *Scheduler) Reload() error {
	return s.reload(context.Background(), false)
}

func (s *Scheduler) ReloadTenant(ctx context.Context) error {
	return s.reload(ctx, true)
}

func (s *Scheduler) reload(ctx context.Context, tenant bool) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	bs, err := s.store.ListEnabledBackups(ctx)
	if err != nil {
		return err
	}
	// SkipIfStillRunning ensures a slow backup never overlaps its next scheduled run.
	c := cron.New(cron.WithChain(cron.SkipIfStillRunning(cron.DefaultLogger)))
	for _, b := range bs {
		if b.Schedule == "" {
			continue // on-demand backup: no automatic runs
		}
		id := b.ID
		if _, err := CronForPreset("custom", b.Schedule); err != nil {
			slog.Warn("backup scheduler: invalid cron, skipping", "backup", id)
			continue
		}
		if _, err := c.AddFunc(b.Schedule, func() {
			ctx := context.Background()
			if tenant {
				ctx = context.WithValue(ctx, scheduledPolicyKey{}, b)
			}
			s.run(ctx, id)
		}); err != nil {
			slog.Warn("backup scheduler: invalid cron, skipping", "backup", id)
		}
	}
	// Swap, start and stop under one lock. Starting outside it let two
	// concurrent Reloads Stop a cron that had not been Started yet and then
	// Start it anyway, leaving a running instance nobody references — duplicate
	// backup runs that Stop could no longer reach.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		if tenant {
			return errors.New("backup scheduler stopped")
		}
		return nil // shutting down: never start a cron that would outlive Stop
	}
	old := s.cron
	s.cron = c
	c.Start()
	if old != nil {
		old.Stop() // non-blocking: signals the scheduler goroutine and returns
	}
	return nil
}

func (s *Scheduler) RetryingReload(life context.Context) func(context.Context) error {
	pending := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-life.Done():
				return
			case <-pending:
			}
			for delay := time.Second; ; delay = min(2*delay, 30*time.Second) {
				timer := time.NewTimer(delay)
				select {
				case <-life.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				ctx, cancel := context.WithTimeout(life, 5*time.Second)
				err := s.ReloadTenant(ctx)
				cancel()
				if err == nil {
					break
				}
			}
		}
	}()
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		err := s.ReloadTenant(ctx)
		if err != nil {
			select {
			case pending <- struct{}{}:
			default:
			}
		}
		return err
	}
}

func (s *Scheduler) entryCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cron == nil {
		return 0
	}
	return len(s.cron.Entries())
}

// Stop halts the scheduler permanently: a Reload racing shutdown (a backup
// mutation arriving as the process exits) must not start a fresh cron.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	if s.cron != nil {
		s.cron.Stop()
	}
}
