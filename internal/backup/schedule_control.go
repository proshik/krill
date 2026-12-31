package backup

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/oplock"
)

type Scope struct {
	Bucket string
	Dir    string
}

func (s Scope) Overlaps(other Scope) bool {
	// Different custom origins can be aliases for the same named bucket.
	return strings.EqualFold(s.Bucket, other.Bucket) &&
		(strings.HasPrefix(s.Dir, other.Dir) || strings.HasPrefix(other.Dir, s.Dir))
}

var (
	ErrUnsafeSchedule = errors.New("backup storage scope is unsafe")
	ErrStaleSchedule  = errors.New("backup scheduler policy changed")
	activeScopes      = struct {
		sync.Mutex
		items map[*Scope]bool
	}{items: make(map[*Scope]bool)}
)

const ScheduleScopeLock = "tenant-backup-scope"

func HasActiveScheduleOverlap(scope Scope) bool {
	activeScopes.Lock()
	defer activeScopes.Unlock()
	for candidate := range activeScopes.items {
		if scope.Overlaps(*candidate) {
			return true
		}
	}
	return false
}

type RuntimeScope struct {
	Scope
	Owner string
}

type runtimeStore interface {
	ScheduleQueries() *db.Queries
}

func ReserveRuntimeScope(ctx context.Context, store any, kind string, id int64) (RuntimeScope, func(), error) {
	if dbStore, ok := store.(runtimeStore); ok {
		return reserveRuntimeScope(ctx, dbStore.ScheduleQueries(), kind, id)
	}
	return RuntimeScope{}, func() {}, nil
}

func reserveRuntimeScope(ctx context.Context, q *db.Queries, kind string, id int64) (RuntimeScope, func(), error) {
	if err := oplock.Acquire(ctx, ScheduleScopeLock); err != nil {
		return RuntimeScope{}, nil, err
	}
	defer oplock.Release(ScheduleScopeLock)
	row, err := q.BackupScheduleRuntime(ctx, db.BackupScheduleRuntimeParams{Kind: kind, ID: id})
	if err != nil {
		return RuntimeScope{}, nil, ErrUnsafeSchedule
	}
	if expected, ok := ctx.Value(scheduledPolicyKey{}).(SchedBackup); ok &&
		(!row.Enabled || row.Schedule == "" || expected.Schedule != row.Schedule || expected.Generation != row.ScheduleGeneration) {
		return RuntimeScope{}, nil, ErrStaleSchedule
	}
	if kind == "bucket" && strings.EqualFold(fmt.Sprint(row.Suffix)[strings.LastIndex(fmt.Sprint(row.Suffix), "/")+1:], row.Bucket) {
		return RuntimeScope{}, nil, ErrUnsafeSchedule
	}
	scope := Scope{Bucket: row.Bucket, Dir: ScheduleDirectory(kind, row.Prefix, fmt.Sprint(row.Suffix))}
	if HasActiveScheduleOverlap(scope) {
		return RuntimeScope{}, nil, ErrUnsafeSchedule
	}
	rows, err := q.BackupScheduleScopes(ctx)
	if err != nil {
		return RuntimeScope{}, nil, ErrUnsafeSchedule
	}
	for _, other := range rows {
		if kind == other.Kind && id == other.ID {
			continue
		}
		if scope.Overlaps(Scope{Bucket: other.Bucket, Dir: ScheduleDirectory(other.Kind, other.Prefix, fmt.Sprint(other.Suffix))}) {
			return RuntimeScope{}, nil, ErrUnsafeSchedule
		}
	}
	runtime := RuntimeScope{Scope: scope}
	if row.RequestedPrefix != nil {
		if _, token, ok := strings.Cut(row.Prefix, ".krill-"); ok && token != "" {
			runtime.Owner = token
		} else {
			return RuntimeScope{}, nil, ErrUnsafeSchedule
		}
	}
	activeScopes.Lock()
	activeScopes.items[&scope] = true
	activeScopes.Unlock()
	return runtime, func() {
		activeScopes.Lock()
		delete(activeScopes.items, &scope)
		activeScopes.Unlock()
	}, nil
}

const LegacyCleanupNote = "backup retention: legacy scope is not verified; no objects were pruned and storage can keep growing"

func PruneScheduleArchives(ctx context.Context, dst Destination, scope RuntimeScope, ext, newestKey string, keep int, allowPrivate bool) string {
	if scope.Owner == "" {
		return LegacyCleanupNote
	}
	objects, err := OwnedScheduleObjects(ctx, dst, scope, func(key string) bool {
		ts, ok := strings.CutSuffix(key, ext)
		if !ok {
			return false
		}
		t, err := time.Parse("2006-01-02T15-04-05Z", ts)
		return err == nil && t.Format("2006-01-02T15-04-05Z") == ts
	}, allowPrivate)
	if err != nil {
		return retentionNote(err, 0)
	}
	sort.Slice(objects, func(i, j int) bool {
		a, b := objects[i], objects[j]
		if a.Key == newestKey || b.Key == newestKey {
			return a.Key == newestKey && b.Key != newestKey
		}
		if a.LastModified.Equal(b.LastModified) {
			return a.Key > b.Key
		}
		return a.LastModified.After(b.LastModified)
	})
	failures := 0
	for _, object := range objects[min(max(1, keep), len(objects)):] {
		if err := DeleteOwnedScheduleObject(ctx, dst, object, allowPrivate); err != nil {
			failures++
		}
	}
	return retentionNote(nil, failures)
}

func ScheduleDirectory(kind, prefix, suffix string) string {
	if kind == "bucket" {
		prefix = strings.Trim(prefix, "/")
	}
	if prefix != "" {
		prefix += "/"
	}
	return prefix + suffix + "/"
}

var schedulePrefixSegment = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

func ValidSchedulePrefix(prefix string) bool {
	if prefix == "" {
		return true
	}
	if len(prefix) > 512 {
		return false
	}
	for part := range strings.SplitSeq(prefix, "/") {
		if part == "." || part == ".." || strings.HasPrefix(part, ".krill-") || !schedulePrefixSegment.MatchString(part) {
			return false
		}
	}
	return true
}
