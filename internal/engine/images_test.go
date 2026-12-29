package engine_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
)

type fakeImages struct {
	mu      sync.Mutex
	set     core.ImageSet
	err     error
	timeout time.Duration
	calls   int
}

func (f *fakeImages) Several(core.Target) bool { return true }

func (f *fakeImages) Timeout(core.Target) time.Duration { return f.timeout }

func (f *fakeImages) Resolve(context.Context, core.Deployment) (core.ImageSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.set, f.err
}

func blogSet() core.ImageSet {
	return core.ImageSet{
		{Repository: "ghcr.io/example-user/blog-api", Tag: appSHA, Digest: digestNew},
		{Repository: "ghcr.io/example-user/blog-web", Tag: appSHA, Digest: digestBad},
	}
}

func imagesHarness() (*harness, *fakeImages) {
	h := newHarness()
	images := &fakeImages{set: blogSet(), timeout: 2 * time.Hour}
	h.options.Images = images
	h.pins.pinFn = func(_ context.Context, _ int, req engine.PinRequest) (engine.PinResult, error) {
		pinned := slices.Clone(req.Deployment.Images)
		for i := range pinned {
			pinned[i].PreviousDigest = digestOld
		}
		return engine.PinResult{Commit: core.Commit{Repository: gitopsRepo, SHA: pinSHA}, Previous: pinned.PreviousDigest(), Images: pinned, Changed: !req.Repin}, nil
	}
	return h, images
}

func TestHandleDeploysSeveralImages(t *testing.T) {
	t.Parallel()

	h, _ := imagesHarness()
	d := h.store.add(deploy())
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	set := blogSet()
	got := h.store.deployment(d.ID)
	if got.State != core.StateSucceeded || got.Digest != set.Digest() || !reflect.DeepEqual(got.Images.Unpinned(), set) || got.Images[1].PreviousDigest != digestOld {
		t.Fatalf("deployment = %+v, want succeeded with the set %s", got, set.Digest())
	}
	if h.resolver.calls() != 0 {
		t.Errorf("the resolver of apps with one image was asked for %v", h.resolver.refs)
	}
	if pins := h.pins.pinRequests(); len(pins) != 1 || pins[0].Digest != set.Digest() || !reflect.DeepEqual(pins[0].Deployment.Images, set) {
		t.Errorf("pin requests = %+v, want one with both images", pins)
	}
	want := []core.BlockRef{{Digest: set.Digest(), CommitSHA: appSHA}, {Digest: digestNew}, {Digest: digestBad}}
	if !slices.Equal(h.blocks.refs, want) {
		t.Errorf("checked blocks of %v, want %v", h.blocks.refs, want)
	}
	for _, tr := range h.store.recorded() {
		if tr.To == core.StatePinning && (!strings.Contains(tr.Message, "blog-api@"+string(digestNew)) || !strings.Contains(tr.Message, "blog-web@"+string(digestBad))) {
			t.Errorf("resolved message = %q, want both images", tr.Message)
		}
	}
}

func TestHandleWaitsForEveryImage(t *testing.T) {
	t.Parallel()

	missing := &engine.ImageNotReadyError{Image: "ghcr.io/example-user/blog-web:" + appSHA, Timeout: time.Hour, Err: errors.New("not found")}
	tests := []struct {
		name      string
		err       error
		after     time.Duration
		wantState core.State
		wantErr   bool
		reason    string
	}{
		{name: "missing", err: missing, after: 30 * time.Minute, wantState: core.StateResolving},
		{name: "missing for too long", err: missing, after: time.Hour, wantState: core.StateFailed, reason: "blog-web:" + appSHA + " was not available within 1h0m0s"},
		{name: "registry error while another image may still be built", err: errors.New("bad gateway"), after: 90 * time.Minute, wantState: core.StateResolving, wantErr: true},
		{name: "registry error for too long", err: errors.New("bad gateway"), after: 2 * time.Hour, wantState: core.StateFailed, reason: "bad gateway"},
		{name: "bad reference", err: engine.ErrPermanent, wantState: core.StateFailed, reason: "resolve the images of example-user/blog@" + appSHA},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h, images := imagesHarness()
			images.err = tt.err
			d := h.store.add(in(core.StateResolving, deploy()))
			h.clock.Advance(tt.after)
			_, err := h.run(t, t.Context(), d.ID)
			got := h.store.deployment(d.ID)
			if (err != nil) != tt.wantErr || got.State != tt.wantState || !strings.Contains(got.FailureReason, tt.reason) {
				t.Errorf("Handle = %v, deployment %s (%q), want %s with %q", err, got.State, got.FailureReason, tt.wantState, tt.reason)
			}
			if pins := h.pins.pinRequests(); len(pins) != 0 {
				t.Errorf("pinned %+v although an image is missing", pins)
			}
		})
	}
}

func TestHandleRefusesASetWithABlockedImage(t *testing.T) {
	t.Parallel()

	for name, digest := range map[string]core.Digest{"the set": blogSet().Digest(), "one image": digestBad} {
		h, _ := imagesHarness()
		h.blocks.digest = digest
		d := h.store.add(deploy())
		if _, err := h.run(t, t.Context(), d.ID); err != nil {
			t.Fatalf("%s: Handle: %v", name, err)
		}
		if got := h.store.deployment(d.ID); got.State != core.StateFailed || !strings.Contains(got.FailureReason, "is blocked by user:bob") || len(h.pins.pinRequests()) != 0 {
			t.Errorf("%s: deployment = %s (%q), want failed before the pin", name, got.State, got.FailureReason)
		}
	}
}

func TestHandleFailsWhenOneImageWasRepinned(t *testing.T) {
	t.Parallel()

	h, _ := imagesHarness()
	changed := blogSet()
	changed[1].Digest = digestOld
	h.pins.images = changed
	d := deploy()
	d.Images = blogSet()
	d.Digest = d.Images.Digest()
	d = h.store.add(in(core.StateVerifying, d))
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	got := h.store.deployment(d.ID)
	if got.State != core.StateFailed || !strings.Contains(got.FailureReason, "no longer pins ghcr.io/example-user/blog-web@"+string(digestBad)+" (it pins ghcr.io/example-user/blog-web@"+string(digestOld)+")") {
		t.Errorf("deployment = %s (%q), want failed naming the web image", got.State, got.FailureReason)
	}
}

func TestHandleFinishesAnImageDeployedBeforeTheAppHadSeveral(t *testing.T) {
	t.Parallel()

	h, _ := imagesHarness()
	d := in(core.StateVerifying, deploy())
	h.pins.images = core.ImageSet{{Repository: d.Image.Repository, Digest: d.Digest}, {Repository: "ghcr.io/example-user/blog-web"}}
	d = h.store.add(d)
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got := h.store.deployment(d.ID); got.State != core.StateSucceeded {
		t.Errorf("deployment = %s (%q), want succeeded: its own image is still pinned", got.State, got.FailureReason)
	}
}

func TestHandleRollsBackSeveralImagesWithoutResolving(t *testing.T) {
	t.Parallel()

	h, images := imagesHarness()
	original := h.store.add(in(core.StateSucceeded, deploy()))
	rb := deploy()
	rb.Kind, rb.RollbackOfID, rb.Images = core.KindRollback, &original.ID, blogSet()
	rb.Digest = rb.Images.Digest()
	rb = h.store.add(rb)
	if _, err := h.run(t, t.Context(), rb.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	got := h.store.deployment(rb.ID)
	if got.State != core.StateSucceeded || !reflect.DeepEqual(got.Images.Unpinned(), blogSet()) || images.calls != 0 {
		t.Errorf("rollback = %s (%q) with %+v after %d resolves, want both recorded digests pinned", got.State, got.FailureReason, got.Images, images.calls)
	}
}
