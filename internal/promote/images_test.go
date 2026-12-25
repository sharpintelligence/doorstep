package promote

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest/apptest"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

const workerImage = "registry.example.com/private/worker"

var (
	workerDigest = core.Digest("sha256:" + strings.Repeat("a", 64))
	newerDigest  = core.Digest("sha256:" + strings.Repeat("b", 64))
)

type imageRepo struct {
	app *github.App
}

func (r imageRepo) repo(ctx context.Context, repository string) (*github.Repo, error) {
	owner, name, _ := strings.Cut(repository, "/")
	return r.app.Repo(ctx, owner, name, github.WriteGitOps)
}

func (r imageRepo) PathCommits(ctx context.Context, repository, ref, path string, limit int) ([]github.CommitInfo, error) {
	repo, err := r.repo(ctx, repository)
	if err != nil {
		return nil, err
	}
	return repo.ListCommits(ctx, ref, path, limit)
}

func (r imageRepo) BranchHead(ctx context.Context, repository, branch string) (string, error) {
	repo, err := r.repo(ctx, repository)
	if err != nil {
		return "", err
	}
	return repo.BranchSHA(ctx, branch)
}

func (r imageRepo) Contains(ctx context.Context, repository, ancestor, descendant string) (bool, error) {
	repo, err := r.repo(ctx, repository)
	if err != nil {
		return false, err
	}
	c, err := repo.Compare(ctx, ancestor, descendant)
	return c.HeadContainsBase(), err
}

func (r imageRepo) compare(ctx context.Context, repository, base, head string) (github.FileComparison, error) {
	repo, err := r.repo(ctx, repository)
	if err != nil {
		return github.FileComparison{}, err
	}
	return repo.CompareFiles(ctx, base, head)
}

type imageSource struct {
	*gitops.Writer
	imageRepo
}

type imageFixture struct {
	repo   *githubtest.Repo
	writer *gitops.Writer
	svc    *Service
	app    App
	git    imageRepo
}

func workerKustomization(digest core.Digest) string {
	return "resources:\n  - deployment.yaml\nimages:\n  - name: " + workerImage + "\n    digest: " + string(digest) + "\n"
}

func newImageFixture(t *testing.T) *imageFixture {
	t.Helper()
	srv := githubtest.NewServer(t)
	repo := srv.AddRepo("acme", "gitops", 7)
	ghApp := apptest.New(t, srv)
	writer := gitops.New(ghApp, gitops.Options{Wait: func(context.Context, time.Duration) error { return nil }})
	repo.Commit("main", "seed", map[string]string{
		"images/worker/Dockerfile":          "FROM scratch\n",
		"apps/worker/kustomization.yaml":    workerKustomization(workerDigest),
		"apps/worker/deployment.yaml":       "kind: Deployment\n",
		"apps/other/kustomization.yaml":     "resources: []\n",
		"images/worker/README.md":           "notes\n",
		"kubernetes/unrelated/config.yaml":  "a: 1\n",
		".github/workflows/images.yaml":     "on: push\n",
		"apps/worker/documentation/info.md": "docs\n",
	})
	repo.CreateBranch("deploy/worker", "main")
	branch := gitops.DeployBranch{App: "worker", Repository: "acme/gitops", Main: "main"}
	app := App{
		Target:      core.AppTarget("worker"),
		Branch:      branch,
		Paths:       []string{"apps/worker", "images/worker"},
		IgnorePaths: []string{"**/*.md"},
		Images: []Image{{
			Repository: workerImage,
			Paths:      []string{"images/worker"},
			Targets: []gitops.Target{{
				App: "worker", Owner: "acme", Repo: "gitops", Branch: "main", Dir: "apps/worker",
				ImageRepository: workerImage, Kustomize: &gitops.KustomizeImage{Name: workerImage}, Mode: gitops.ModeCommit,
			}},
			ResolveTimeout: time.Hour,
		}},
	}
	git := imageRepo{app: ghApp}
	svc, err := New(Options{
		Apps:         []App{app},
		Branches:     writer,
		Trees:        writer,
		Applications: fakeApplications{},
		Git:          git,
		Compare:      git.compare,
		Images:       imageSource{Writer: writer, imageRepo: git},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &imageFixture{repo: repo, writer: writer, svc: svc, app: app, git: git}
}

func (f *imageFixture) carried(t *testing.T) string {
	t.Helper()
	sha, _ := f.repo.BranchSHA("deploy/worker")
	return sha
}

func TestARepinOnMainIsNotAChange(t *testing.T) {
	t.Parallel()

	f := newImageFixture(t)
	base := f.carried(t)
	repin := f.repo.Commit("main", "pin", map[string]string{"apps/worker/kustomization.yaml": workerKustomization(newerDigest)})
	if change := f.svc.Change(t.Context(), f.app.Target, base, repin); !change.Empty() {
		t.Errorf("Change(re-pin) = %+v, want empty", change)
	}
	edit := f.repo.Commit("main", "edit", map[string]string{"apps/worker/kustomization.yaml": strings.Replace(workerKustomization(newerDigest), "deployment.yaml", "statefulset.yaml", 1)})
	if change := f.svc.Change(t.Context(), f.app.Target, base, edit); len(change.Files) != 1 {
		t.Errorf("Change(edit beside the pin) = %+v, want the kustomization", change)
	}
}

func TestContentVersionIgnoresThePinnedDigest(t *testing.T) {
	t.Parallel()

	f := newImageFixture(t)
	before, err := f.svc.Content(t.Context(), f.app.Target, f.carried(t))
	if err != nil {
		t.Fatalf("Content: %v", err)
	}
	repin := f.repo.Commit("main", "pin", map[string]string{"apps/worker/kustomization.yaml": workerKustomization(newerDigest)})
	after, err := f.svc.Content(t.Context(), f.app.Target, repin)
	if err != nil {
		t.Fatalf("Content: %v", err)
	}
	if before.Version() != after.Version() {
		t.Errorf("versions differ by the digest alone: %v and %v", before, after)
	}
	if _, ok := after["images/worker/Dockerfile"]; !ok {
		t.Errorf("Content() = %v, want the image's build inputs", after)
	}
}

func TestBuildsCarryTheRunningDigestUntilTheImageChanges(t *testing.T) {
	t.Parallel()

	f := newImageFixture(t)
	manifests := f.repo.Commit("main", "scale", map[string]string{"apps/worker/deployment.yaml": "kind: Deployment\nreplicas: 2\n"})
	builds, err := f.svc.Builds(t.Context(), f.app.Target, manifests)
	if err != nil {
		t.Fatalf("Builds: %v", err)
	}
	if len(builds) != 1 || builds[0].Carried != workerDigest || builds[0].Tag != "" {
		t.Fatalf("Builds(manifest change) = %+v, want the running digest carried", builds)
	}

	built := f.repo.Commit("main", "bump base image", map[string]string{"images/worker/Dockerfile": "FROM busybox\n"})
	later := f.repo.Commit("main", "unrelated", map[string]string{"kubernetes/unrelated/config.yaml": "a: 2\n"})
	f.repo.Commit("main", "docs", map[string]string{"images/worker/README.md": "more notes\n"})
	builds, err = f.svc.Builds(t.Context(), f.app.Target, later)
	if err != nil {
		t.Fatalf("Builds: %v", err)
	}
	if len(builds) != 1 || builds[0].Tag != built || builds[0].Carried != "" {
		t.Fatalf("Builds(image change) = %+v, want tag %s", builds, built)
	}
}

func TestPromotedDigestReadsTheTargetsPromotionCommit(t *testing.T) {
	t.Parallel()

	f := newImageFixture(t)
	built := f.repo.Commit("main", "bump base image", map[string]string{"images/worker/Dockerfile": "FROM busybox\n"})
	_, err := f.writer.Promote(t.Context(), gitops.PromoteRequest{
		Branch: f.app.Branch, Deployment: 9, Kind: core.KindDeploy, Since: time.Now(),
		AppCommit: core.Commit{Repository: "acme/gitops", SHA: built},
		Files:     []gitops.File{{Path: "apps/worker/kustomization.yaml", Content: []byte(workerKustomization(newerDigest))}},
	})
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	f.repo.Commit("main", "pin on main", map[string]string{"apps/worker/kustomization.yaml": workerKustomization(newerDigest)})

	digest, found, err := f.svc.PromotedDigest(t.Context(), f.app.Target, f.app.Images[0], built)
	if err != nil || !found || digest != newerDigest {
		t.Fatalf("PromotedDigest() = %s, %v, %v; want %s from the promotion commit", digest, found, err, newerDigest)
	}
	if _, found, err := f.svc.PromotedDigest(t.Context(), f.app.Target, f.app.Images[0], strings.Repeat("c", 40)); err != nil || found {
		t.Errorf("PromotedDigest(never promoted) = %v, %v; want not found", found, err)
	}
}

func TestARepinOfTwoImagesInOneFileIsNotAChange(t *testing.T) {
	t.Parallel()

	f := newImageFixture(t)
	const webImage = "registry.example.com/private/web"
	web := f.app.Images[0]
	web.Repository, web.Paths = webImage, []string{"images/web"}
	webTarget := web.Targets[0]
	webTarget.ImageRepository, webTarget.Kustomize = webImage, &gitops.KustomizeImage{Name: webImage}
	web.Targets = []gitops.Target{webTarget}
	app := f.app
	app.Images = append(slices.Clone(app.Images), web)
	svc, err := New(Options{
		Apps: []App{app}, Branches: f.writer, Trees: f.writer, Applications: fakeApplications{},
		Git: f.git, Compare: f.git.compare, Images: imageSource{Writer: f.writer, imageRepo: f.git},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	both := func(worker, webDigest core.Digest) string {
		return workerKustomization(worker) + "  - name: " + webImage + "\n    digest: " + string(webDigest) + "\n"
	}
	base := f.repo.Commit("main", "pin web too", map[string]string{"apps/worker/kustomization.yaml": both(workerDigest, workerDigest)})
	repin := f.repo.Commit("main", "pin both", map[string]string{"apps/worker/kustomization.yaml": both(newerDigest, newerDigest)})
	if change := svc.Change(t.Context(), app.Target, base, repin); !change.Empty() {
		t.Errorf("Change(re-pin of both images) = %+v, want empty", change)
	}
}
