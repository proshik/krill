package deploy

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestStopApplicationDuringApply(t *testing.T) {
	eng := newStopEngine()
	eng.deployStarted, eng.deployRelease = make(chan struct{}), make(chan struct{})
	eng.neverConverge = true
	store := newFakeStore(imageApp())
	d := newDeployer(eng, &mockBuilder{}, store)
	d.Start(t.Context())
	defer d.Stop()
	release := sync.OnceFunc(func() { close(eng.deployRelease) })
	defer release()
	id, err := d.EnqueueErr(1, TriggerAPI)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-eng.deployStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("deploy did not reach apply")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		result, err := StopApplication(ctx, d, eng, 1, "owner@example.test")
		if err == nil && (!result.Scaled || len(result.Cancelled) != 0) {
			err = errors.New("expected scale, not cancellation, during apply")
		}
		done <- err
	}()
	waitFor(t, func() bool {
		d.admitMu.Lock()
		defer d.admitMu.Unlock()
		return d.appStops[1] > 0
	})
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return store.depStatus(id) == "error" })
	if got := eng.log(); !slices.Equal(got, []string{"deploy-start", "deploy-end", "scale"}) {
		t.Fatalf("service writes: %v", got)
	}
	if store.appStatus(1) != StatusIdle || store.depError(id) != "stopped by owner@example.test before the service converged" {
		t.Fatalf("status %q, deployment %q", store.appStatus(1), store.depError(id))
	}
}

func TestStopApplicationBeforeScale(t *testing.T) {
	eng := newStopEngine()
	store := newFakeStore(imageApp())
	d := newDeployer(eng, &mockBuilder{}, store)
	t.Cleanup(d.Stop)
	id, err := d.EnqueueErr(1, TriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := StopApplication(t.Context(), d, nil, 1, "admin"); err == nil || result.FailedAt != StopScale || len(result.Cancelled) != 0 || store.depStatus(id) != "" {
		t.Fatal("missing engine must refuse before cancellation")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := StopApplication(ctx, d, eng, 1, "admin")
	if !errors.Is(err, context.Canceled) || result.FailedAt != StopCancel || result.Scaled || len(eng.log()) != 0 || store.appStatus(1) == StatusIdle {
		t.Fatalf("stop before scale: %+v, %v", result, err)
	}
}
