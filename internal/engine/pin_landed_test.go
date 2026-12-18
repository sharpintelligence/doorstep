package engine_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
)

const pinPull = 7

func TestAPinWithAnUnknownOutcomeIsRetriedAndThenNeedsAPerson(t *testing.T) {
	t.Parallel()

	h := newHarness()
	d := h.store.add(in(core.StatePinning, deploy()))
	h.pins.pinFn = func(ctx context.Context, n int, req engine.PinRequest) (engine.PinResult, error) {
		if want := min(n-1, 1) * pinPull; req.PullRequest != want {
			t.Errorf("attempt %d names pull request %d, want %d", n, req.PullRequest, want)
		}
		for range 2 {
			if err := req.MergeRequested(ctx, pinPull); err != nil {
				t.Errorf("MergeRequested: %v", err)
			}
		}
		return engine.PinResult{}, fmt.Errorf("the pin may already be live: %w", engine.ErrPinUnverified)
	}
	if _, err := h.run(t, t.Context(), d.ID); !errors.Is(err, engine.ErrPinUnverified) {
		t.Fatalf("before the deadline = %v, want a retry", err)
	}
	h.clock.Advance(engine.DefaultPinTimeout)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("at the deadline: %v", err)
	}
	failed := h.store.deployment(d.ID)
	if failed.State != core.StateFailed || !strings.Contains(failed.FailureReason, "gave up after") || !strings.Contains(failed.FailureReason, "may already be live") {
		t.Errorf("deployment = %s %q, want failed with a reason to check", failed.State, failed.FailureReason)
	}
	if got := h.notifier.kinds(); !slices.Equal(got, []core.NotificationKind{core.NotificationDeployFailed}) || len(h.pins.abandoned()) != 0 {
		t.Errorf("notifications = %v, abandoned = %+v, want one failure and nothing abandoned", got, h.pins.abandoned())
	}
	if notes := h.store.recordedNotes(); len(notes) != 1 {
		t.Errorf("notes = %+v, want the pull request once", notes)
	}
}

func TestAMergeIsNotRequestedWithoutItsRecord(t *testing.T) {
	t.Parallel()

	h := newHarness()
	d := h.store.add(in(core.StatePinning, deploy()))
	h.pins.pinFn = func(ctx context.Context, _ int, req engine.PinRequest) (engine.PinResult, error) {
		h.store.takeOver()
		return engine.PinResult{}, req.MergeRequested(ctx, pinPull)
	}
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if number, _ := h.store.PinPullRequest(t.Context(), d.ID); number != 0 {
		t.Errorf("recorded pull request %d without the lease", number)
	}
}

func TestACancelledPinIsReportedOnce(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		abandonErr error
		want       int
	}{
		{"misplaced", engine.ErrNeedsAttention, 1},
		{"unknown", engine.ErrPinUnverified, 1},
		{"abandoned", nil, 0},
		{"not abandoned", errors.New("502"), 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness()
			d := h.store.add(in(core.StatePinning, deploy()))
			h.clock.Advance(time.Minute)
			if tt.abandonErr != nil {
				h.pins.abandonErr = fmt.Errorf("abc is on deploy/ntfy: %w", tt.abandonErr)
			}
			h.pins.pinFn = func(ctx context.Context, _ int, req engine.PinRequest) (engine.PinResult, error) {
				if err := req.MergeRequested(ctx, pinPull); err != nil {
					t.Errorf("MergeRequested: %v", err)
				}
				h.store.setState(d.ID, core.StateCancelled)
				h.engine(t).Cancelled(ctx, d.ID)
				return engine.PinResult{}, fmt.Errorf("stopped: %w", engine.ErrNeedsAttention)
			}
			if _, err := h.run(t, t.Context(), d.ID); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			h.engine(t).Cancelled(t.Context(), d.ID)

			var reports []core.Notification
			for _, n := range h.notifier.all() {
				if n.Kind == core.NotificationDeployFailed {
					reports = append(reports, n)
				}
			}
			if len(reports) != tt.want {
				t.Fatalf("reports = %+v, want %d", reports, tt.want)
			}
			if tt.want == 1 && !strings.Contains(reports[0].Deployment.FailureReason, "abc is on deploy/ntfy") {
				t.Errorf("report = %+v, want it to name the commit and branch", reports[0])
			}
			for _, req := range h.pins.abandoned() {
				if req.PullRequest != pinPull {
					t.Errorf("abandon names pull request %d, want %d", req.PullRequest, pinPull)
				}
			}
			if state := h.store.deployment(d.ID).State; state != core.StateCancelled {
				t.Errorf("deployment is %s, want cancelled", state)
			}
		})
	}
}

func failureReports(h *harness) []core.Notification {
	var reports []core.Notification
	for _, n := range h.notifier.all() {
		if n.Kind == core.NotificationDeployFailed {
			reports = append(reports, n)
		}
	}
	return reports
}

func TestAPinThatFailsIsReportedOnceWithItsStrayPin(t *testing.T) {
	t.Parallel()

	h := newHarness()
	d := h.store.add(in(core.StatePinning, deploy()))
	h.pins.abandonErr = fmt.Errorf("abc is on deploy/ntfy: %w", engine.ErrNeedsAttention)
	h.pins.pinFn = func(context.Context, int, engine.PinRequest) (engine.PinResult, error) {
		return engine.PinResult{}, fmt.Errorf("branch protection: %w", engine.ErrPermanent)
	}
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	reports := failureReports(h)
	if len(reports) != 1 || !strings.Contains(reports[0].Message, "abc is on deploy/ntfy") {
		t.Errorf("reports = %+v, abandoned %d, state %s, want one that also names the stray pin", reports, len(h.pins.abandoned()), h.store.deployment(d.ID).State)
	}
}

func TestAPinThatCannotBeLookedUpIsReported(t *testing.T) {
	t.Parallel()

	h := newHarness()
	started := h.clock.Now()
	cancelled := in(core.StateCancelled, deploy())
	cancelled.StartedAt = &started
	d := h.store.add(cancelled)
	h.store.pinReadErr = errors.New("database is down")
	h.engine(t).Cancelled(t.Context(), d.ID)
	reports := failureReports(h)
	if len(reports) != 1 || !strings.Contains(reports[0].Deployment.FailureReason, "database is down") || len(h.pins.abandoned()) != 0 {
		t.Errorf("reports = %+v, abandoned = %+v, want one report and nothing abandoned blindly", reports, h.pins.abandoned())
	}
}
