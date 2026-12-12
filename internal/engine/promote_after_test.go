package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
)

type fakeOrder struct {
	mu     sync.Mutex
	orders []core.PromotionOrder
	err    error
	asked  []core.DeploymentID
}

func (o *fakeOrder) PromotionOrder(_ context.Context, d core.Deployment) (core.PromotionOrder, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.asked = append(o.asked, d.ID)
	if o.err != nil {
		return core.PromotionOrder{}, o.err
	}
	if len(o.orders) == 0 {
		return core.PromotionOrder{}, nil
	}
	next := o.orders[0]
	if len(o.orders) > 1 {
		o.orders = o.orders[1:]
	}
	return next, nil
}

func orderedHarness(orders ...core.PromotionOrder) (*harness, *fakeOrder) {
	h, _ := promotedHarness()
	o := &fakeOrder{orders: orders}
	h.options.Order = o
	return h, o
}

func waitFor(app string) core.PromotionOrder {
	return core.PromotionOrder{Wait: &core.QueueWait{Reason: core.WaitPromoteAfter, App: app, DeploymentID: 9, DeploymentNumber: 3}}
}

func TestAdmitWaitsForTheNamedAppsPromotion(t *testing.T) {
	t.Parallel()

	h, o := orderedHarness(waitFor("controller"), core.PromotionOrder{})
	d := h.store.add(promotedDeploy())
	result, err := h.run(t, t.Context(), d.ID)
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if result.RequeueAfter != engine.DefaultOrderPollInterval {
		t.Errorf("RequeueAfter = %s, want %s", result.RequeueAfter, engine.DefaultOrderPollInterval)
	}
	if got := h.store.states(); len(got) != 0 {
		t.Errorf("transitions while waiting = %v, want none", got)
	}
	if got := h.gates.evaluated(); len(got) != 0 {
		t.Errorf("gates evaluated while waiting: %v", got)
	}

	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle after the wait: %v", err)
	}
	want := []core.State{core.StateResolving, core.StatePinning, core.StateSyncing, core.StateVerifying, core.StateSucceeded}
	if got := h.store.states(); !slices.Equal(got, want) {
		t.Errorf("transitions = %v, want %v", got, want)
	}
	if !slices.Equal(o.asked, []core.DeploymentID{d.ID, d.ID}) {
		t.Errorf("order asked for %v, want the deployment twice", o.asked)
	}
}

func TestAdmitFailsWithoutRollingBackWhenTheNamedAppFailed(t *testing.T) {
	t.Parallel()

	const reason = "controller deployment #3 of 0123456789ab failed, so this promotion did not start (promote.after)"
	h, _ := orderedHarness(core.PromotionOrder{Refusal: reason})
	rollbacks := &fakeRollbacks{store: h.store, enabled: true}
	h.options.Rollbacks = rollbacks
	d := h.store.add(promotedDeploy())
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	got := h.store.deployment(d.ID)
	if got.State != core.StateFailed || got.FailureReason != reason {
		t.Fatalf("deployment = %s %q, want failed with the refusal", got.State, got.FailureReason)
	}
	recorded := h.store.recorded()
	var data struct {
		Stage            core.State        `json:"stage"`
		FailureClass     core.FailureClass `json:"failure_class"`
		RollbackEligible bool              `json:"rollback_eligible"`
	}
	if err := json.Unmarshal(recorded[len(recorded)-1].Data, &data); err != nil {
		t.Fatalf("failure data: %v", err)
	}
	if data.Stage != core.StateQueued || data.FailureClass != core.FailureConfiguration || data.RollbackEligible {
		t.Errorf("failure data = %+v, want a configuration failure while queued, not eligible for rollback", data)
	}
	if n := len(rollbacks.received()); n != 0 {
		t.Errorf("rolled back %d times, want never", n)
	}
	if len(h.pins.pinRequests()) != 0 || len(h.gates.evaluated()) != 0 {
		t.Errorf("pinned or gated a refused promotion")
	}
	if kinds := h.notifier.kinds(); !slices.Equal(kinds, []core.NotificationKind{core.NotificationDeployFailed}) {
		t.Errorf("notifications = %v, want one deploy.failed", kinds)
	}
}

func TestAdmitRetriesWhenTheOrderCannotBeRead(t *testing.T) {
	t.Parallel()

	h, o := orderedHarness()
	o.err = errors.New("connection refused")
	d := h.store.add(promotedDeploy())
	if _, err := h.run(t, t.Context(), d.ID); err == nil {
		t.Fatal("Handle succeeded while the order could not be read")
	}
	if got := h.store.deployment(d.ID).State; got != core.StateQueued {
		t.Errorf("state = %s, want queued", got)
	}
}

func TestRollbacksNeverWaitForOtherApps(t *testing.T) {
	t.Parallel()

	h, o := orderedHarness(waitFor("controller"))
	d := promotedDeploy()
	d.Kind = core.KindRollback
	target := core.DeploymentID(1)
	d.RollbackOfID = &target
	d = h.store.add(d)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(o.asked) != 0 {
		t.Errorf("a rollback asked for the promotion order")
	}
	if got := h.store.states(); len(got) == 0 || got[0] != core.StateResolving {
		t.Errorf("transitions = %v, want the rollback to start", got)
	}
}
