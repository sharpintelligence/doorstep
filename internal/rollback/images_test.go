package rollback_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/rollback"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

var blogImages = []string{"ghcr.io/acme/blog-api", "ghcr.io/acme/blog-web"}

func imagesOf(sha string, api, web core.Digest) core.ImageSet {
	return core.ImageSet{
		{Repository: "ghcr.io/acme/blog-api", Tag: sha, Digest: api, PreviousDigest: digestD},
		{Repository: "ghcr.io/acme/blog-web", Tag: sha, Digest: web, PreviousDigest: digestD},
	}
}

func severalImages(sha string, api, web core.Digest) core.Deployment {
	set := imagesOf(sha, api, web)
	d := deployment(blog, core.StateSucceeded, sha, set.Digest())
	d.Image, d.Images = core.ImageRef{Repository: blogImages[0], Tag: sha}, set
	return d
}

func imagesService(t *testing.T, repo rollback.Repository) *rollback.Service {
	t.Helper()
	svc, err := rollback.New(rollback.Options{Repository: repo, Images: func(core.Target) []string { return blogImages }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc
}

func TestRollbackRestoresEveryImage(t *testing.T) {
	t.Parallel()

	f := newFakeRepo()
	f.add(severalImages(sha1, digestA, digestA))
	target := f.add(severalImages(sha2, digestA, digestB))
	bad := f.add(severalImages(sha3, digestA, digestC))
	result, err := imagesService(t, f).Rollback(t.Context(), rollback.Request{Target: blog, Actor: alice})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if result.To.ID != target.ID {
		t.Errorf("rolled back to %d, want %d: it differs in the web image only", result.To.ID, target.ID)
	}
	if rb := result.Rollback; rb.Digest != target.Digest || !reflect.DeepEqual(rb.Images, target.Images.Unpinned()) {
		t.Errorf("rollback pins %+v (%s), want %+v (%s) without what the target replaced", rb.Images, rb.Digest, target.Images.Unpinned(), target.Digest)
	}
	if result.Block == nil || result.Block.Digest != bad.Digest || result.Block.Commit.SHA != sha3 {
		t.Errorf("block = %+v, want the set %s and commit %s", result.Block, bad.Digest, sha3)
	}
}

func TestRollbackTargetsWithSeveralImages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		to     core.Deployment
		block  core.Digest
		want   error
		reason string
	}{
		{name: "one image before the app had several", to: deployment(blog, core.StateSucceeded, sha1, digestA), want: core.ErrInvalidRollback, reason: "not the images the app has now"},
		{name: "one image is blocked", to: severalImages(sha1, digestA, digestB), block: digestB, want: core.ErrBlocked},
		{name: "the set is blocked", to: severalImages(sha1, digestA, digestB), block: imagesOf(sha1, digestA, digestB).Digest(), want: core.ErrBlocked},
		{name: "the set that runs", to: severalImages(sha1, digestA, digestC), want: core.ErrInvalidRollback, reason: "pick an earlier version"},
		{name: "another set", to: severalImages(sha1, digestB, digestB)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeRepo()
			to := f.add(tt.to)
			current := f.add(severalImages(sha3, digestA, digestC))
			var blocks []core.Block
			if tt.block != "" {
				blocks = append(blocks, f.addBlock(core.Block{Target: blog, Digest: tt.block, CreatedBy: "user:bob"}))
			}
			svc := imagesService(t, f)
			if got := svc.Eligible(&current, to, blocks); got != (tt.want == nil) {
				t.Errorf("Eligible() = %t, want %t", got, tt.want == nil)
			}
			_, err := svc.Rollback(t.Context(), rollback.Request{Target: blog, ToDeployment: &to.ID, Actor: alice})
			if !errors.Is(err, tt.want) || tt.reason != "" && !strings.Contains(err.Error(), tt.reason) {
				t.Errorf("Rollback() error = %v, want %v with %q", err, tt.want, tt.reason)
			}
		})
	}
}

func TestAppWithOneImageDoesNotRollBackToSeveral(t *testing.T) {
	t.Parallel()

	f := newFakeRepo()
	several := f.add(severalImages(sha1, digestA, digestB))
	f.add(deployment(blog, core.StateSucceeded, sha3, digestC))
	svc, _ := newService(t, f)
	if _, err := svc.Rollback(t.Context(), rollback.Request{Target: blog, Actor: alice}); !errors.Is(err, core.ErrNoRollbackTarget) {
		t.Errorf("Rollback() error = %v, want ErrNoRollbackTarget", err)
	}
	if _, err := svc.Rollback(t.Context(), rollback.Request{Target: blog, ToDeployment: &several.ID, Actor: alice}); !errors.Is(err, core.ErrInvalidRollback) {
		t.Errorf("Rollback() error = %v, want ErrInvalidRollback", err)
	}
}

func TestPostgresAutomaticRollbackOfSeveralImages(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	deployed := func(sha string, api, web core.Digest, path ...core.State) core.Deployment {
		t.Helper()
		d, _, err := st.EnqueueDeployment(t.Context(), pgDeployment(sha), core.PriorityNormal)
		if err != nil {
			t.Fatalf("EnqueueDeployment: %v", err)
		}
		set := imagesOf(sha, api, web)
		d = advance(t, st, d, core.StateResolving)
		if d, err = st.SetLineage(t.Context(), d.ID, core.Lineage{Digest: set.Digest(), Images: set}, "worker", ""); err != nil {
			t.Fatalf("SetLineage: %v", err)
		}
		return advance(t, st, d, path...)
	}
	good := deployed(sha1, digestA, digestB, core.StatePinning, core.StateSyncing, core.StateVerifying, core.StateSucceeded)
	bad := deployed(sha2, digestA, digestC, core.StatePinning, core.StateSyncing)

	svc := imagesService(t, rollback.NewRepository(st))
	result, err := svc.Automatic(t.Context(), rollback.AutomaticRequest{
		Deployment: bad, Trigger: rollback.TriggerSyncFailed, Reason: "it crashed", Actor: core.Actor{Kind: core.ActorSystem, ID: "doorstep"},
		Fail: func(rollback.Plan) (store.Transition, error) {
			return store.Transition{ID: bad.ID, From: bad.State, To: core.StateFailed, Actor: "doorstep", Message: "it crashed", FailureReason: "it crashed"}, nil
		},
	})
	if err != nil {
		t.Fatalf("Automatic: %v", err)
	}
	if result.Plan.Outcome != rollback.OutcomeQueued || result.Plan.To.ID != good.ID {
		t.Fatalf("plan = %+v, want a rollback to %d", result.Plan, good.ID)
	}
	if rb := result.Plan.Rollback; rb.Digest != good.Digest || !reflect.DeepEqual(rb.Images, good.Images.Unpinned()) {
		t.Errorf("rollback pins %+v, want %+v", rb.Images, good.Images.Unpinned())
	}
	if _, found, err := svc.Blocked(t.Context(), blog, core.Commit{}, bad.Digest); err != nil || !found {
		t.Errorf("Blocked(%s) = %t, %v; want the failed set blocked", bad.Digest, found, err)
	}
	if _, found, err := svc.Blocked(t.Context(), blog, core.Commit{}, digestA); err != nil || found {
		t.Errorf("Blocked(%s) = %t, %v; an image both sets hold must not be blocked", digestA, found, err)
	}
}

func TestRollbackToADigestNamesOneVersion(t *testing.T) {
	t.Parallel()

	f := newFakeRepo()
	single := f.add(deployment(blog, core.StateSucceeded, sha1, digestA))
	f.add(severalImages(sha2, digestA, digestB))
	f.add(deployment(blog, core.StateSucceeded, sha3, digestC))
	svc, _ := newService(t, f)
	result, err := svc.Rollback(t.Context(), rollback.Request{Target: blog, ToDigest: digestA, Actor: alice})
	if err != nil || result.To.ID != single.ID {
		t.Errorf("Rollback() to %s = %d, %v; want %d, not the newer set that holds the image", digestA, result.To.ID, err, single.ID)
	}

	f = newFakeRepo()
	older := f.add(severalImages(sha1, digestA, digestB))
	f.add(severalImages(sha2, digestA, digestC))
	if _, err := imagesService(t, f).Rollback(t.Context(), rollback.Request{Target: blog, ToDigest: digestA, Actor: alice}); !errors.Is(err, core.ErrInvalidRollback) || !strings.Contains(err.Error(), "never deployed") {
		t.Errorf("Rollback() to one image's digest error = %v, want it refused as no version", err)
	}
	result, err = imagesService(t, f).Rollback(t.Context(), rollback.Request{Target: blog, ToDigest: older.Digest, Actor: alice})
	if err != nil || result.To.ID != older.ID {
		t.Errorf("Rollback() to the set = %d, %v; want %d", result.To.ID, err, older.ID)
	}
}
