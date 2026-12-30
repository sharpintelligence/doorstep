package gitops

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
)

const (
	shopAPI = "ghcr.io/acme/shop-api"
	shopWeb = "ghcr.io/acme/shop-web"
)

func shopSet(api, web core.Digest) core.ImageSet {
	return core.ImageSet{{Repository: shopAPI, Tag: appSHA, Digest: api}, {Repository: shopWeb, Tag: appSHA, Digest: web}}
}

func shopRequest(api, web core.Digest) Request {
	req := deployRequest()
	req.Target.ImageRepository, req.Target.Kustomize = shopAPI, &KustomizeImage{Name: shopAPI}
	req.Target.Others = []ImagePin{{ImageRepository: shopWeb, Kustomize: &KustomizeImage{Name: shopWeb}}}
	req.Images = shopSet(api, web)
	req.Digest = req.Images.Digest()
	return req
}

func shopKustomization(ref string, api, web core.Digest) string {
	return "# the shop\nresources:\n  - github.com/acme/blog//deploy?ref=" + ref + "\nimages:\n" +
		"  - name: " + shopAPI + " # api\n    digest: " + string(api) + "\n" +
		"  - name: ghcr.io/acme/other\n    digest: " + string(digestD) + "\n" +
		"  - name: " + shopWeb + "\n    digest: \"" + string(web) + "\"\n"
}

func shopValues(api, web core.Digest) string {
	return "api:\n  image: " + shopAPI + "@" + string(api) + "\nweb:\n  image:\n    digest: " + string(web) + "\n"
}

func TestPinWritesEveryImageInOneCommit(t *testing.T) {
	t.Parallel()

	yamlRequest := shopRequest(digestB, digestC)
	yamlRequest.Target.Kustomize = nil
	yamlRequest.Target.YAML = &YAMLValue{File: "values.yaml", Path: []string{"api", "image"}, Format: FormatReference}
	yamlRequest.Target.Others = []ImagePin{{ImageRepository: shopWeb, YAML: &YAMLValue{File: "values.yaml", Path: []string{"web", "image", "digest"}, Format: FormatDigest}}}
	withRef := shopRequest(digestB, digestC)
	withRef.Target.SourceRef = &SourceRef{Host: "github.com", Repository: "acme/blog"}
	pull := shopRequest(digestB, digestC)
	pull.Target.Mode = ModePullRequest
	values := strings.TrimSuffix(kustomizationPath, "kustomization.yaml") + "values.yaml"

	tests := []struct {
		name, path, before, after string
		req                       Request
	}{
		{name: "kustomize", path: kustomizationPath, before: shopKustomization("v1", digestA, digestA), after: shopKustomization("v1", digestB, digestC), req: shopRequest(digestB, digestC)},
		{name: "one image changes", path: kustomizationPath, before: shopKustomization("v1", digestB, digestA), after: shopKustomization("v1", digestB, digestC), req: shopRequest(digestB, digestC)},
		{name: "with the source ref", path: kustomizationPath, before: shopKustomization("v1", digestA, digestA), after: shopKustomization(appSHA, digestB, digestC), req: withRef},
		{name: "only the source ref changes", path: kustomizationPath, before: shopKustomization("v1", digestB, digestC), after: shopKustomization(appSHA, digestB, digestC), req: withRef},
		{name: "yaml", path: values, before: shopValues(digestA, digestA), after: shopValues(digestB, digestC), req: yamlRequest},
		{name: "pull request", path: kustomizationPath, before: shopKustomization("v1", digestA, digestA), after: shopKustomization("v1", digestB, digestC), req: pull},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, Options{})
			f.repo.Seed("main", tt.path, tt.before)
			got, err := f.writer.Pin(t.Context(), tt.req)
			if err != nil {
				t.Fatalf("Pin() error = %v", err)
			}
			if content := f.mainFile(t, tt.path); content != tt.after {
				t.Errorf("file =\n%s\nwant\n%s", content, tt.after)
			}
			if commits := f.repo.Commits("main"); len(commits) != 2 || !got.Changed || got.Commit.SHA != commits[0].SHA {
				t.Errorf("Pin() = %+v with %d commits, want one commit on top of the first", got, len(commits))
			}
			if web, _ := got.Images.Of(shopWeb); web.Digest != digestC || web.PreviousDigest == "" || got.Previous != got.Images.PreviousDigest() {
				t.Errorf("Pin() images = %+v, previous %s; want what each one replaced", got.Images, got.Previous)
			}
			again, err := f.writer.Pin(t.Context(), tt.req)
			if err != nil || again.Changed || again.Commit != got.Commit || again.Previous != got.Previous || !reflect.DeepEqual(again.Images, got.Images) {
				t.Errorf("second Pin() = %+v, %v; want the first commit and what each image replaced", again, err)
			}
			pinned, err := f.writer.Current(t.Context(), tt.req.Target)
			if api, _ := pinned.Images.Of(shopAPI); err != nil || pinned.Digest != tt.req.Digest || api.Digest != digestB {
				t.Errorf("Current() = %+v, %v; want the set %s", pinned, err, tt.req.Digest)
			}
		})
	}
}

func TestPinWritesNothingUnlessEveryPinExists(t *testing.T) {
	t.Parallel()

	for _, mode := range []Mode{ModeCommit, ModePullRequest} {
		f := newFixture(t, Options{})
		content := "images:\n  - name: " + shopAPI + "\n    digest: " + string(digestA) + "\n"
		f.repo.Seed("main", kustomizationPath, content)
		req := shopRequest(digestB, digestC)
		req.Target.Mode = mode
		if _, err := f.writer.Pin(t.Context(), req); !errors.Is(err, ErrPinNotFound) {
			t.Errorf("%s: Pin() error = %v, want ErrPinNotFound", mode, err)
		}
		if got := f.mainFile(t, kustomizationPath); got != content || len(f.repo.Pulls()) != 0 {
			t.Errorf("%s: a pin was written although the web image has none:\n%s", mode, got)
		}
	}
}

func TestPinPullRequestRewritesATamperedImage(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, shopKustomization("v1", digestA, digestA))
	req := shopRequest(digestB, digestC)
	req.Target.Mode = ModePullRequest
	var once atomic.Bool
	f.hook(func(method, path string) {
		if method == http.MethodGet && path == pullPath && once.CompareAndSwap(false, true) {
			f.repo.Commit("doorstep/blog-42", "another web image", map[string]string{kustomizationPath: shopKustomization("v1", digestB, digestD)})
		}
	})
	if _, err := f.writer.Pin(t.Context(), req); err != nil {
		t.Fatalf("Pin() error = %v", err)
	}
	if got, want := f.mainFile(t, kustomizationPath), shopKustomization("v1", digestB, digestC); got != want {
		t.Errorf("merged\n%s\nwant\n%s", got, want)
	}
}

func TestPinRefusesImagesTheTargetDoesNotHave(t *testing.T) {
	t.Parallel()

	one := deployRequest()
	one.Images = shopSet(digestA, digestB)
	one.Digest = one.Images.Digest()
	missing := shopRequest(digestA, digestB)
	missing.Images = nil
	otherFile := shopRequest(digestA, digestB)
	otherFile.Target.Others[0].Kustomize = nil
	otherFile.Target.Others[0].YAML = &YAMLValue{File: "web.yaml", Path: []string{"digest"}, Format: FormatDigest}
	twice := shopRequest(digestA, digestB)
	twice.Target.Others[0].ImageRepository = shopAPI
	wrong := shopRequest(digestA, digestB)
	wrong.Digest = digestA
	for name, tt := range map[string]struct {
		req  Request
		want string
	}{
		"several for one":      {one, "the deployment holds ghcr.io/acme/shop-api and ghcr.io/acme/shop-web, but blog is configured with ghcr.io/acme/blog"},
		"one for several":      {missing, "the deployment holds one image"},
		"another file":         {otherFile, "not in the file of the other images"},
		"the same image twice": {twice, "pinned twice"},
		"another digest":       {wrong, "not the digest of the images"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, Options{})
			f.repo.Seed("main", kustomizationPath, shopKustomization("v1", digestC, digestC))
			if _, err := f.writer.Pin(t.Context(), tt.req); !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Pin() error = %v, want ErrInvalidRequest with %q", err, tt.want)
			}
			if len(f.repo.Commits("main")) != 1 {
				t.Error("Pin() wrote a commit")
			}
		})
	}
}

func TestFormatMessageOfSeveralImages(t *testing.T) {
	t.Parallel()

	req := shopRequest(digestB, digestC)
	req.Images[0].PreviousDigest, req.Images[1].PreviousDigest = digestB, digestA
	previous := req.Images.PreviousDigest()
	subject, body, err := FormatMessage(req, previous, "")
	if err != nil {
		t.Fatalf("FormatMessage() error = %v", err)
	}
	if want := "deploy(blog): pin 2 images of acme/blog@0123456789ab"; subject != want {
		t.Errorf("subject = %q, want %q", subject, want)
	}
	for _, want := range []string{"\n- " + shopAPI + "@" + string(digestB) + " (unchanged)\n", "\n- " + shopWeb + "@" + string(digestC) + "\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	got := ParseMessage(subject + "\n\n" + body)
	if got.Digest != req.Digest || got.PreviousDigest != previous || got.Image != "" ||
		!reflect.DeepEqual(got.Images, []string{shopAPI + "@" + string(digestB), shopWeb + "@" + string(digestC)}) {
		t.Errorf("ParseMessage() = %+v", got)
	}

	of := core.DeploymentID(41)
	req.Kind, req.RollbackOf, req.RollbackOfNumber = core.KindRollback, &of, 6
	subject, body, err = FormatMessage(req, previous, "")
	if err != nil || subject != "rollback(blog): pin 2 images of acme/blog@0123456789ab" || !strings.Contains(body, "reverting deployment 6:") {
		t.Errorf("rollback message = %q, %q, %v", subject, body, err)
	}
}

func TestStageListsEveryImage(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	head := f.repo.Seed("main", kustomizationPath, "images: []\n")
	target := stagingTarget()
	target.ImageRepository, target.Images = "", []string{shopAPI, shopWeb}
	run := core.StagingRun{App: "blog", Deployment: 42, Nonce: "a1b2c3"}
	staged := StagingCandidate{Commit: core.Commit{Repository: "acme/blog", SHA: appSHA}}
	for _, i := range shopSet(digestA, digestB) {
		staged.Images = append(staged.Images, StagingImage{Repository: i.Repository, Digest: string(i.Digest), Reference: i.Reference()})
	}
	if _, err := f.writer.Stage(t.Context(), target, run, staged); err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	content, _ := f.repo.File("doorstep-staging", StagingPath(run))
	var got StagingFile
	if err := json.Unmarshal([]byte(content), &got); err != nil {
		t.Fatalf("staging file: %v", err)
	}
	if strings.Contains(content, `"image":`) || !reflect.DeepEqual(got.Images, staged.Images) || got.Overlay.Revision != head || got.Source.Commit != appSHA {
		t.Errorf("staging file = %s, want both images, no single image and the overlay at %s", content, head)
	}
	if removed, err := f.writer.Unstage(t.Context(), target.StagingBranch, StagingPath(run)); err != nil || !removed {
		t.Fatalf("Unstage() = %t, %v", removed, err)
	}
	commits := f.repo.Commits("doorstep-staging")
	for i, prefix := range []string{"unstage(blog): acme/blog@0123456789ab", "stage(blog): acme/blog@0123456789ab"} {
		if !strings.HasPrefix(commits[i].Message, prefix) {
			t.Errorf("commit %d = %q, want %q", i, commits[i].Message, prefix)
		}
	}

	partial := staged
	partial.Images = staged.Images[:1]
	for name, bad := range map[string]struct {
		target    StagingTarget
		candidate StagingCandidate
	}{
		"an image is missing":       {target, partial},
		"several for one image":     {stagingTarget(), StagingCandidate{Digest: digestA, Commit: staged.Commit, Images: staged.Images}},
		"one digest for the images": {target, candidate(digestA)},
	} {
		if _, err := f.writer.Stage(t.Context(), bad.target, run, bad.candidate); !errors.Is(err, ErrInvalidStagingRequest) {
			t.Errorf("%s: Stage() error = %v, want ErrInvalidStagingRequest", name, err)
		}
	}
}

func TestAbandonClosesThePullRequestAfterTheImagesWereReconfigured(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, kustomization(digestA))
	f.repo.CreateBranch("doorstep/blog-42", "main")
	f.repo.AddPull(githubtest.PullRequest{Title: "pin", Head: "doorstep/blog-42", Base: "main"})
	req := pullRequestRequest()
	req.Target.Others = []ImagePin{{ImageRepository: shopWeb, Kustomize: &KustomizeImage{Name: shopWeb}}}
	if err := f.writer.Abandon(t.Context(), req); err != nil {
		t.Fatalf("Abandon() error = %v", err)
	}
	if pulls := f.repo.Pulls(); pulls[0].State != "closed" || pulls[0].Merged {
		t.Errorf("pull request = %+v, want it closed", pulls[0])
	}
}
