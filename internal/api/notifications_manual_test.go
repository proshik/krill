package api

import (
	"testing"
	"time"
)

func TestNotificationDispatchRefusesElapsedWallDeadline(t *testing.T) {
	start := time.Now()
	deadline := start.Add(20 * time.Second)
	if !notificationDeadlineOpen(start.Add(19*time.Second).Round(0), deadline) {
		t.Fatal("live delivery window was rejected")
	}
	for _, elapsed := range []time.Duration{20 * time.Second, 31 * time.Second} {
		if notificationDeadlineOpen(start.Add(elapsed).Round(0), deadline) {
			t.Fatal("delivery allowed at or after the wall-clock deadline")
		}
	}
}
