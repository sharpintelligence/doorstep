package store_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

var shopRepositories = []string{"ghcr.io/acme/shop-web", "ghcr.io/acme/shop-api"}

func shopImages(sha, web string) core.ImageSet {
	digest := func(c string) core.Digest { return core.Digest("sha256:" + strings.Repeat(c, 64)) }
	return core.ImageSet{
		{Repository: "ghcr.io/acme/shop-api", Tag: sha, Digest: digest("a")},
		{Repository: "ghcr.io/acme/shop-web", Tag: sha, Digest: digest(web)},
	}
}

func deployedShop(t *testing.T, st *store.Store, images core.ImageSet) core.Deployment {
	t.Helper()
	d := mustAdvance(t, st, mustCreate(t, st, deploymentOf("shop", images[0].Tag), 0), core.StateResolving)
	pinning, err := st.TransitionDeployment(t.Context(), store.Transition{
		ID: d.ID, From: core.StateResolving, To: core.StatePinning, Actor: "worker", Lineage: core.Lineage{Digest: images.Digest(), Images: images},
	})
	if err != nil {
		t.Fatalf("TransitionDeployment to pinning: %v", err)
	}
	return mustAdvance(t, st, pinning, core.StateSucceeded)
}

func TestSeveralImagesAreStored(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	images := shopImages(randomSHA(t), "b")
	d := deployedShop(t, st, images)
	if d.Digest != images.Digest() || !reflect.DeepEqual(d.Images, images) {
		t.Errorf("deployment holds %s and %+v, want %s and %+v", d.Digest, d.Images, images.Digest(), images)
	}
	if err := d.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
	if n := queryInt(t, st, "SELECT count(*) FROM deployments WHERE image_digest IS NOT NULL"); n != 0 {
		t.Errorf("image_digest is set for a set of images; an earlier release would pin it as one image")
	}

	of := d.ID
	rollback := deploymentOf("shop", images[0].Tag)
	rollback.Kind, rollback.RollbackOfID, rollback.Digest, rollback.Images = core.KindRollback, &of, images.Digest(), images
	queued := mustCreate(t, st, rollback, 0)
	if queued.Digest != images.Digest() || !reflect.DeepEqual(queued.Images, images) {
		t.Errorf("queued rollback holds %s and %+v", queued.Digest, queued.Images)
	}
	pinned := shopImages(images[0].Tag, "b")
	pinned[0].PreviousDigest, pinned[1].PreviousDigest = otherDigest, otherDigest
	updated, err := st.SetLineage(t.Context(), queued.ID, core.Lineage{Digest: pinned.Digest(), PreviousDigest: pinned.PreviousDigest(), Images: pinned}, "worker", "")
	if err != nil {
		t.Fatalf("SetLineage: %v", err)
	}
	if !reflect.DeepEqual(updated.Images, pinned) || updated.PreviousDigest != pinned.PreviousDigest() {
		t.Errorf("after SetLineage images = %+v, previous %s", updated.Images, updated.PreviousDigest)
	}
	note := lastEvent(t, st, queued.ID, core.EventNote)
	if note.data["images_digest"] != string(pinned.Digest()) || note.data["image_digest"] != nil || len(note.data["images"].([]any)) != 2 {
		t.Errorf("event data = %v, want the images and their digest", note.data)
	}
}

func TestSeveralImagesNeedTheirDigest(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreateIn(t, st, newDeployment("shop"), core.StateResolving)
	images := shopImages(testSHA, "b")
	if _, err := st.SetLineage(t.Context(), d.ID, core.Lineage{Digest: testDigest, Images: images}, "worker", ""); err == nil {
		t.Error("SetLineage accepted images with the digest of something else")
	}
	if _, err := st.SetLineage(t.Context(), d.ID, core.Lineage{Digest: images[0].Digest, Images: images[:1]}, "worker", ""); err == nil {
		t.Error("SetLineage accepted a set of one image")
	}
}

func TestListDeploymentsByDigestOfOneImage(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	first := deployedShop(t, st, shopImages(randomSHA(t), "b"))
	second := deployedShop(t, st, shopImages(randomSHA(t), "c"))
	tests := []struct {
		name   string
		digest core.Digest
		want   []core.DeploymentID
	}{
		{name: "the set", digest: first.Digest, want: []core.DeploymentID{first.ID}},
		{name: "an image of both", digest: first.Images[0].Digest, want: []core.DeploymentID{second.ID, first.ID}},
		{name: "an image of one", digest: second.Images[1].Digest, want: []core.DeploymentID{second.ID}},
		{name: "unknown", digest: testDigest},
	}
	for _, tt := range tests {
		page, err := st.ListDeployments(t.Context(), store.DeploymentFilter{App: "shop", Digest: tt.digest})
		if err != nil {
			t.Fatalf("%s: ListDeployments: %v", tt.name, err)
		}
		var got []core.DeploymentID
		for _, d := range page.Items {
			got = append(got, d.ID)
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: deployments = %v, want %v", tt.name, got, tt.want)
		}
		page, err = st.ListDeployments(t.Context(), store.DeploymentFilter{App: "shop", Version: tt.digest})
		if wantVersion := tt.name == "the set"; err != nil || (len(page.Items) == 1) != wantVersion {
			t.Errorf("%s: deployments of version %s = %d, %v; only a set's own digest names a version", tt.name, tt.digest, len(page.Items), err)
		}
	}
}

func TestLastSuccessfulDeploymentOfSeveralImages(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	target := core.Target{App: "shop", Environment: "prod"}
	single := deploymentOf("shop", randomSHA(t))
	one := mustAdvance(t, st, mustCreate(t, st, single, 0), core.StateResolving)
	one, err := st.SetLineage(t.Context(), one.ID, core.Lineage{Digest: testDigest}, "worker", "")
	if err != nil {
		t.Fatalf("SetLineage: %v", err)
	}
	one = mustAdvance(t, st, one, core.StateSucceeded)
	oldest := deployedShop(t, st, shopImages(randomSHA(t), "b"))
	older := deployedShop(t, st, shopImages(randomSHA(t), "c"))
	running := deployedShop(t, st, shopImages(randomSHA(t), "d"))

	last := func(f store.SuccessFilter) core.DeploymentID {
		t.Helper()
		d, err := st.LastSuccessfulDeployment(t.Context(), target, f)
		if errors.Is(err, core.ErrNotFound) {
			return 0
		}
		if err != nil {
			t.Fatalf("LastSuccessfulDeployment: %v", err)
		}
		return d.ID
	}
	exclude := core.Version{Digest: running.Digest}
	if got := last(store.SuccessFilter{Exclude: exclude, Images: shopRepositories}); got != older.ID {
		t.Errorf("target = %d, want %d: it differs from what runs in one image", got, older.ID)
	}
	if got := last(store.SuccessFilter{Exclude: exclude}); got != one.ID {
		t.Errorf("target of an app with one image = %d, want %d", got, one.ID)
	}
	if got := last(store.SuccessFilter{Exclude: exclude, Images: append([]string{"ghcr.io/acme/shop-worker"}, shopRepositories...)}); got != 0 {
		t.Errorf("target of an app with another set of images = %d, want none", got)
	}
	mustBlock(t, st, core.Block{Target: target, Digest: older.Digest, CreatedBy: "alice"})
	if got := last(store.SuccessFilter{Exclude: exclude, Images: shopRepositories}); got != oldest.ID {
		t.Errorf("target = %d, want %d: the set of %d is blocked", got, oldest.ID, older.ID)
	}
	mustBlock(t, st, core.Block{Target: target, Digest: oldest.Images[1].Digest, CreatedBy: "alice"})
	if got := last(store.SuccessFilter{Exclude: exclude, Images: shopRepositories}); got != 0 {
		t.Errorf("target = %d, want none: one image of %d is blocked", got, oldest.ID)
	}
}
