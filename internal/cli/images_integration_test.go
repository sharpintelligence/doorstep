package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/argocd/argocdtest"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/gitops"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const imagesEngineConfig = `
notifications:
  - name: hooks
    type: webhook
    url_env: TEST_HOOK_URL
    events: [deploy.succeeded, deploy.failed, deploy.rolled_back]
apps:
  - name: blog
    source:
      repo: example-user/shop
      required_checks: [test]
      deployments: false
    images:
      - repository: ghcr.io/example-user/shop-api
      - repository: ghcr.io/example-user/shop-web
    gitops:
      repo: example-user/homelab
      path: apps/blog
    auto_rollback: true
    retry:
      enabled: false
    notify: [hooks]
`

type shopFixture struct {
	*engineFixture
	shop *githubtest.Repo
}

func newShopFixture(t *testing.T) *shopFixture {
	t.Helper()
	f := newEngineFixture(t)
	shop := f.github.AddRepo("example-user", "shop", 1)
	shop.Seed("main", "README.md", "shop\n")
	api, web := f.registry.Repo("example-user/shop-api"), f.registry.Repo("example-user/shop-web")
	seed := f.homelab.Commit("main", "add the shop", map[string]string{enginePinFile: "images:\n  - name: " + api + "\n    newTag: initial\n  - name: " + web + "\n    newTag: initial\n"})
	f.argo.Set(syncedTo(seed))
	return &shopFixture{engineFixture: f, shop: shop}
}

func (s *engineServe) pushShop(f *shopFixture, files map[string]string) (core.DeploymentID, string, core.ImageSet) {
	s.t.Helper()
	sha := f.shop.Commit("main", "change the shop", files)
	var set core.ImageSet
	for _, name := range []string{"example-user/shop-api", "example-user/shop-web"} {
		set = append(set, core.DeployedImage{Repository: f.registry.Repo(name), Tag: sha, Digest: core.Digest(f.registry.Push(name, sha))})
	}
	f.github.SetCheckRuns("example-user", "shop", sha, githubtest.CheckRun{ID: 1, Name: "test", Status: "completed", Conclusion: "success"})
	body := `{"ref":"refs/heads/main","after":"` + sha + `","repository":{"full_name":"example-user/shop"},"sender":{"login":"octocat"}}`
	if code, resp := postPush(s.t, "http://"+s.addr+"/webhooks/github", "delivery-"+sha, intakeTestSecret, body); code != http.StatusOK {
		s.t.Fatalf("push %s = %d %s", sha, code, resp)
	}
	deadline := time.Now().Add(engineWaitLimit)
	for {
		commits, err := s.store.TrackedCommits(s.t.Context(), "example-user/shop", sha)
		if err == nil && len(commits) == 1 && commits[0].DeploymentID != nil {
			return *commits[0].DeploymentID, sha, set
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("commit %s was not enqueued: %+v, %v\n%s", sha, commits, err, s.stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *shopFixture) assertPins(t *testing.T, want core.ImageSet) {
	t.Helper()
	content, _ := f.homelab.File("main", enginePinFile)
	for _, i := range want {
		if !strings.Contains(content, "digest: "+string(i.Digest)) {
			t.Errorf("pin file does not hold %s:\n%s", i.Reference(), content)
		}
	}
}

func TestEngineDeploysAndRollsBackSeveralImagesTogether(t *testing.T) {
	t.Parallel()

	f := newShopFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.followGitOps(ctx, syncedTo)
	s := startEngineServeWith(t, f.engineFixture, imagesEngineConfig)

	first, _, firstSet := s.pushShop(f, map[string]string{"api/main.go": "1", "web/index.html": "1"})
	d := s.awaitState(first, core.StateSucceeded, core.StateFailed)
	if d.State != core.StateSucceeded || d.Digest != firstSet.Digest() || !slices.Equal(d.Images.Unpinned(), firstSet) {
		t.Fatalf("first deployment = %+v, want succeeded with %+v", d, firstSet)
	}
	f.assertPins(t, firstSet)
	commits := len(f.homelab.Commits("main"))

	second, _, secondSet := s.pushShop(f, map[string]string{"api/main.go": "2", "web/index.html": "2"})
	d = s.awaitState(second, core.StateSucceeded, core.StateFailed)
	if d.State != core.StateSucceeded || d.PreviousDigest != firstSet.Digest() || d.Images[1].PreviousDigest != firstSet[1].Digest {
		t.Fatalf("second deployment = %+v, want succeeded over %s", d, firstSet.Digest())
	}
	f.assertPins(t, secondSet)
	if got := len(f.homelab.Commits("main")); got != commits+1 {
		t.Errorf("GitOps commits grew from %d to %d, want one commit for both images", commits, got)
	}

	code, out, errOut := s.cli(s.token(core.RoleDeployer), "rollback", "blog", "-o", "json")
	if code != 0 {
		t.Fatalf("rollback = %d: %s", code, errOut)
	}
	var rolled struct {
		Deployment struct {
			ID core.DeploymentID `json:"id"`
		} `json:"deployment"`
	}
	if err := json.Unmarshal([]byte(out), &rolled); err != nil {
		t.Fatalf("rollback output %q: %v", out, err)
	}
	rb := s.awaitState(rolled.Deployment.ID, core.StateSucceeded, core.StateFailed)
	if rb.State != core.StateSucceeded || rb.Digest != firstSet.Digest() || rb.PreviousDigest != secondSet.Digest() {
		t.Fatalf("rollback = %+v, want succeeded back to %s", rb, firstSet.Digest())
	}
	f.assertPins(t, firstSet)
	head := f.homelab.Commits("main")
	if len(head) != commits+2 {
		t.Errorf("the rollback wrote %d commits, want 1", len(head)-commits-1)
	}
	trailers := gitops.ParseMessage(head[0].Message)
	if len(trailers.Images) != 2 || trailers.Digest != firstSet.Digest() || !slices.Contains(trailers.Blocks, secondSet.Digest()) {
		t.Errorf("rollback commit trailers = %+v, want both images and a block of %s", trailers, secondSet.Digest())
	}
	s.stop()
}

func TestEngineRollsBackEveryImageAfterAFailedSync(t *testing.T) {
	t.Parallel()

	f := newShopFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pins := 0
	f.followGitOps(ctx, func(sha string) argocdtest.Application {
		if pins++; pins == 2 {
			return syncFailedAt(sha)
		}
		return syncedTo(sha)
	})
	s := startEngineServeWith(t, f.engineFixture, imagesEngineConfig)

	first, _, firstSet := s.pushShop(f, map[string]string{"api/main.go": "1"})
	s.awaitState(first, core.StateSucceeded)
	second, _, secondSet := s.pushShop(f, map[string]string{"web/index.html": "2"})
	if d := s.awaitState(second, core.StateFailed, core.StateSucceeded); d.State != core.StateFailed || d.Digest != secondSet.Digest() {
		t.Fatalf("second deployment = %+v, want failed", d)
	}
	page, err := s.store.ListDeployments(t.Context(), store.DeploymentFilter{App: "blog", Kinds: []core.Kind{core.KindRollback}})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("rollbacks = %+v, %v, want one", page.Items, err)
	}
	rb := s.awaitState(page.Items[0].ID, core.StateSucceeded, core.StateFailed)
	if rb.State != core.StateSucceeded || !slices.Equal(rb.Images.Unpinned(), firstSet) {
		t.Errorf("automatic rollback = %+v, want both images of deployment %d", rb, first)
	}
	f.assertPins(t, firstSet)
	s.stop()
}

func TestEngineOpensOnePullRequestForSeveralImages(t *testing.T) {
	t.Parallel()

	f := newShopFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.followGitOps(ctx, syncedTo)
	s := startEngineServeWith(t, f.engineFixture, imagesEngineConfig+"    deploy:\n      mode: pull_request\n")

	id, sha, set := s.pushShop(f, map[string]string{"api/main.go": "1"})
	if d := s.awaitState(id, core.StateSucceeded, core.StateFailed); d.State != core.StateSucceeded {
		t.Fatalf("deployment = %+v, want succeeded", d)
	}
	f.assertPins(t, set)
	pulls := f.homelab.Pulls()
	if len(pulls) != 1 || !pulls[0].Merged || !strings.Contains(pulls[0].Title, "pin 2 images of example-user/shop@"+sha[:12]) {
		t.Errorf("pull requests = %+v, want one merged for both images", pulls)
	}
	s.stop()
}

func TestEngineStagesSeveralImagesBeforeThePin(t *testing.T) {
	t.Parallel()

	f := newShopFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.followGitOps(ctx, syncedTo)
	f.renderStagingRuns()
	s := startEngineServeWith(t, f.engineFixture, imagesEngineConfig+"    staging:\n      enabled: true\n      path: apps/blog-staging\n")

	id, sha, set := s.pushShop(f, map[string]string{"api/main.go": "1"})
	d := s.awaitState(id, core.StateSucceeded, core.StateFailed)
	if d.State != core.StateSucceeded || !slices.Contains(s.transitions(id), core.StateStaging) || d.Digest != set.Digest() {
		t.Fatalf("deployment = %+v, want succeeded with both images after staging", d)
	}
	f.assertPins(t, set)
	var subjects []string
	for _, c := range f.homelab.Commits("doorstep-staging-images") {
		subject, _, _ := strings.Cut(c.Message, "\n")
		subjects = append(subjects, subject)
	}
	if want := "stage(blog): example-user/shop@" + sha[:12]; !slices.Contains(subjects, want) || slices.Contains(f.homelab.Branches(), "doorstep-staging") {
		t.Errorf("staging subjects = %q on branches %v, want %q on a branch of its own", subjects, f.homelab.Branches(), want)
	}
	s.stop()
}

const imagePathsEngineConfig = imagesEngineConfig + `    migrations:
      paths: [migrations]
`

func imagePathsConfig() string {
	c := strings.Replace(imagePathsEngineConfig, "shop-api\n", "shop-api\n        paths: [api, go.mod]\n", 1)
	return strings.Replace(c, "shop-web\n", "shop-web\n        paths: [web]\n", 1)
}

func TestEngineLeavesAnUnchangedImageAlone(t *testing.T) {
	t.Parallel()

	f := newShopFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var fail atomic.Bool
	f.followGitOps(ctx, func(sha string) argocdtest.Application {
		if fail.CompareAndSwap(true, false) {
			return syncFailedAt(sha)
		}
		return syncedTo(sha)
	})
	s := startEngineServeWith(t, f.engineFixture, imagePathsConfig())

	deploy := func(want core.State, files map[string]string) (core.Deployment, core.ImageSet) {
		t.Helper()
		id, _, set := s.pushShop(f, files)
		d := s.awaitState(id, core.StateSucceeded, core.StateFailed, core.StateSkipped)
		if d.State != want {
			t.Fatalf("deployment %d = %s (%s), want %s\n%s", id, d.State, d.FailureReason, want, s.stderr.String())
		}
		return d, set
	}
	assertImages := func(what string, d core.Deployment, api, web core.DeployedImage) {
		t.Helper()
		if want := (core.ImageSet{api, web}); !slices.Equal(d.Images.Unpinned(), want) {
			t.Errorf("%s: images = %+v, want %+v", what, d.Images.Unpinned(), want)
		}
		f.assertPins(t, d.Images)
	}

	_, first := deploy(core.StateSucceeded, map[string]string{"api/main.go": "1", "go.mod": "1", "web/index.html": "1"})
	d, webOnly := deploy(core.StateSucceeded, map[string]string{"web/index.html": "2"})
	assertImages("web only", d, first[0], webOnly[1])
	if msg := f.homelab.Commits("main")[0].Message; !strings.Contains(msg, first[0].Reference()+" (unchanged)") {
		t.Errorf("pin commit does not say the API is unchanged: %q", msg)
	}

	deploy(core.StateSkipped, map[string]string{"api/README.md": "docs"})
	d, afterSkip := deploy(core.StateSucceeded, map[string]string{"web/index.html": "3"})
	assertImages("after a skipped commit that touched the api directory", d, afterSkip[0], afterSkip[1])

	d, shared := deploy(core.StateSucceeded, map[string]string{"go.mod": "2"})
	assertImages("a file shared with the api", d, shared[0], afterSkip[1])

	fail.Store(true)
	bad, _ := deploy(core.StateFailed, map[string]string{"api/main.go": "broken"})
	page, err := s.store.ListDeployments(t.Context(), store.DeploymentFilter{App: "blog", Kinds: []core.Kind{core.KindRollback}})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("rollbacks = %+v, %v, want one of deployment %d", page.Items, err, bad.ID)
	}
	rb := s.awaitState(page.Items[0].ID, core.StateSucceeded, core.StateFailed)
	assertImages("the automatic rollback", rb, shared[0], afterSkip[1])

	d, fixed := deploy(core.StateSucceeded, map[string]string{"web/index.html": "4"})
	assertImages("a web change on top of the rolled back api change", d, fixed[0], fixed[1])

	d, _ = deploy(core.StateSucceeded, map[string]string{"Makefile": "1"})
	assertImages("a file no image is built from", d, fixed[0], fixed[1])

	d, migration := deploy(core.StateSucceeded, map[string]string{"migrations/1.sql": "1"})
	assertImages("a migration outside every path", d, migration[0], migration[1])
	if !d.Migration {
		t.Error("the release is not flagged as a migration")
	}

	code, out, errOut := s.cli(s.token(core.RoleDeployer), "rollback", "blog", "--confirm-migration-rollback", "-o", "json")
	var rolled struct {
		Deployment struct {
			ID core.DeploymentID `json:"id"`
		} `json:"deployment"`
	}
	if err := json.Unmarshal([]byte(out), &rolled); code != 0 || err != nil {
		t.Fatalf("rollback = %d: %s %v", code, errOut, err)
	}
	rb = s.awaitState(rolled.Deployment.ID, core.StateSucceeded, core.StateFailed)
	assertImages("a rollback across the migration", rb, fixed[0], fixed[1])
	d, after := deploy(core.StateSucceeded, map[string]string{"web/index.html": "5"})
	assertImages("a web change that ships the rolled back migration again", d, after[0], after[1])
	s.stop()
}
