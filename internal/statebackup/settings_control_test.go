package statebackup

import (
	"errors"
	"testing"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/secret"
	"github.com/proshik/krill/internal/testutil"
)

func TestStateBackupSQLCompareAndSet(t *testing.T) {
	secret.Init("fixture-cas-encryption")
	t.Cleanup(func() { secret.Init("") })
	ctx := t.Context()
	pool := testutil.NewTestDB(t)
	s := NewDBStore(db.New(pool))
	other := NewDBStore(db.New(pool))
	verifyOne := func(left, right func() error) {
		t.Helper()
		errs := make(chan error, 2)
		start := make(chan struct{})
		go func() { <-start; errs <- left() }()
		go func() { <-start; errs <- right() }()
		close(start)
		a, b := <-errs, <-errs
		if !((a == nil && errors.Is(b, ErrStaleRevision)) || (b == nil && errors.Is(a, ErrStaleRevision))) {
			t.Fatalf("expected one saved and one stale, got %v and %v", a, b)
		}
	}
	initial := sample()
	verifyOne(func() error { return s.SaveAt(ctx, initial) }, func() error { return other.SaveAt(ctx, initial) })
	v, err := s.LoadView(ctx)
	if err != nil || v.Version == 0 {
		t.Fatalf("load versioned settings: %v", err)
	}
	v.Schedule = "0 4 * * *"
	verifyOne(func() error { return s.SetPolicyAt(ctx, v) }, func() error { return other.SetEnabledAt(ctx, v.Version, true) })
}
