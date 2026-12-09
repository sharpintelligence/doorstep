package cli

import (
	"context"
	"testing"
	"time"
)

func TestSweepEveryRunsAtStartAndOnEachTick(t *testing.T) {
	t.Parallel()

	runs := make(chan struct{}, 16)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- sweepEvery(10*time.Millisecond, func(context.Context) { runs <- struct{}{} })(ctx)
	}()
	for i := range 3 {
		select {
		case <-runs:
		case <-time.After(5 * time.Second):
			t.Fatalf("sweep %d never ran", i+1)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("sweepEvery = %v, want nil", err)
	}
}

func TestEndedSweepsRunEveryFiveMinutes(t *testing.T) {
	t.Parallel()

	if endedSweepInterval != 5*time.Minute {
		t.Errorf("endedSweepInterval = %s, want 5m", endedSweepInterval)
	}
}
