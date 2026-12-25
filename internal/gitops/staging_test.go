package gitops

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
)

func stagingTarget() StagingTarget {
	return StagingTarget{
		StagingBranch:   StagingBranch{Owner: "acme", Repo: "gitops", Branch: "doorstep-staging"},
		GitOpsBranch:    "main",
		Overlay:         "apps/blog/staging",
		ImageRepository: blogImage,
	}
}

func promotedStagingTarget() StagingTarget {
	return StagingTarget{
		StagingBranch: StagingBranch{Owner: "acme", Repo: "gitops", Branch: "doorstep-staging"},
		GitOpsBranch:  "main",
		Overlay:       "kubernetes/staging/ntfy",
		Paths:         []string{"kubernetes/apps/ntfy", "kubernetes/app-baseline"},
	}
}

func promotedCandidate(sha string) StagingCandidate {
	return StagingCandidate{Commit: core.Commit{Repository: "acme/gitops", SHA: sha}}
}

func candidate(digest core.Digest) StagingCandidate {
	return StagingCandidate{Digest: digest, Commit: core.Commit{Repository: "acme/blog", SHA: appSHA}}
}

func TestStageCreatesTheOrphanBranchAndTheRunFile(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	head := f.repo.Seed("main", kustomizationPath, "images: []\n")
	run := core.StagingRun{App: "blog", Deployment: 42, Nonce: "a1b2c3"}

	staged, err := f.writer.Stage(t.Context(), stagingTarget(), run, candidate(digestA))
	if err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	wantPath := "staging/blog/blog-stage-42-a1b2c3.json"
	if !staged.Changed || staged.Path != wantPath || staged.Commit.Repository != "acme/gitops" || staged.Commit.SHA == "" {
		t.Fatalf("Stage() = %+v", staged)
	}

	commits := f.repo.Commits("doorstep-staging")
	if len(commits) != 2 || len(commits[1].Parents) != 0 {
		t.Fatalf("staging branch commits = %+v, want a file commit on an orphan root", commits)
	}
	if _, ok := f.repo.File("doorstep-staging", kustomizationPath); ok {
		t.Fatal("staging branch inherited the gitops tree")
	}
	if mainHead, _ := f.repo.BranchSHA("main"); mainHead != head {
		t.Fatal("staging changed the gitops branch")
	}

	content, ok := f.repo.File("doorstep-staging", wantPath)
	if !ok {
		t.Fatalf("no %s on the staging branch", wantPath)
	}
	var got StagingFile
	if err := json.Unmarshal([]byte(content), &got); err != nil {
		t.Fatalf("staging file %q: %v", content, err)
	}
	want := StagingFile{
		App:         "blog",
		Deployment:  42,
		Environment: "blog-stage-42-a1b2c3",
		Nonce:       "a1b2c3",
		Namespace:   "blog-stage-42-a1b2c3",
		Image:       StagingImage{Repository: blogImage, Digest: string(digestA), Reference: blogImage + "@" + string(digestA)},
		Overlay:     StagingOverlay{Repository: "acme/gitops", Path: "apps/blog/staging", Revision: head},
		Source:      StagingSource{Repository: "acme/blog", Commit: appSHA},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("staging file = %+v, want %+v", got, want)
	}

	message := commits[0].Message
	if subject, _, _ := strings.Cut(message, "\n"); subject != "stage(blog): "+blogImage+"@sha256:aaaaaaaaaaaa" {
		t.Errorf("subject = %q", subject)
	}
	trailers := ParseMessage(message)
	if trailers.App != "blog" || trailers.Deployment != 42 || trailers.Image != blogImage || trailers.Digest != digestA || trailers.Kind != "" {
		t.Errorf("trailers = %+v", trailers)
	}
}

func TestStageRecordsTheCandidateSource(t *testing.T) {
	t.Parallel()

	for _, pinSourceRef := range []bool{false, true} {
		t.Run(fmt.Sprintf("pin_source_ref %t", pinSourceRef), func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, Options{})
			f.repo.Seed("main", kustomizationPath, "images: []\n")
			run := core.StagingRun{App: "blog", Deployment: 42, Nonce: "a1b2c3"}
			target := stagingTarget()
			target.PinSourceRef = pinSourceRef

			if _, err := f.writer.Stage(t.Context(), target, run, candidate(digestA)); err != nil {
				t.Fatalf("Stage() error = %v", err)
			}
			content, _ := f.repo.File("doorstep-staging", StagingPath(run))
			var file map[string]any
			if err := json.Unmarshal([]byte(content), &file); err != nil {
				t.Fatalf("staging file %q: %v", content, err)
			}
			want := map[string]any{"repository": "acme/blog", "commit": appSHA, "pin_ref": pinSourceRef}
			if got := file["source"]; !reflect.DeepEqual(got, want) {
				t.Errorf("source = %v, want %v", got, want)
			}
			for _, key := range []string{"app", "deployment", "environment", "nonce", "namespace", "image", "overlay"} {
				if _, ok := file[key]; !ok {
					t.Errorf("staging file has no %q", key)
				}
			}
		})
	}
}

func TestStagePromotedAppRendersTheMergedCommit(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	merged := f.repo.Seed("main", "kubernetes/apps/ntfy/kustomization.yaml", "resources: []\n")
	later := f.repo.Commit("main", "later merge", map[string]string{"kubernetes/apps/ntfy/kustomization.yaml": "resources: [a.yaml]\n"})
	run := core.StagingRun{App: "ntfy", Deployment: 7, Nonce: "a1b2c3"}

	staged, err := f.writer.Stage(t.Context(), promotedStagingTarget(), run, promotedCandidate(merged))
	if err != nil || !staged.Changed {
		t.Fatalf("Stage() = %+v, %v", staged, err)
	}
	content, ok := f.repo.File("doorstep-staging", StagingPath(run))
	if !ok {
		t.Fatalf("no %s on the staging branch", StagingPath(run))
	}
	var got StagingFile
	if err := json.Unmarshal([]byte(content), &got); err != nil {
		t.Fatalf("staging file %q: %v", content, err)
	}
	want := StagingFile{
		App:         "ntfy",
		Deployment:  7,
		Environment: "ntfy-stage-7-a1b2c3",
		Nonce:       "a1b2c3",
		Namespace:   "ntfy-stage-7-a1b2c3",
		Overlay:     StagingOverlay{Repository: "acme/gitops", Path: "kubernetes/staging/ntfy", Revision: merged},
		Source:      StagingSource{Repository: "acme/gitops", Commit: merged, Paths: []string{"kubernetes/apps/ntfy", "kubernetes/app-baseline"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("staging file = %+v, want %+v (not the later head %s)", got, want, later)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(content), &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["image"]; ok {
		t.Errorf("a promoted app's staging file has an image: %s", content)
	}

	message := f.repo.Commits("doorstep-staging")[0].Message
	if subject, _, _ := strings.Cut(message, "\n"); subject != "stage(ntfy): acme/gitops@"+merged[:12] {
		t.Errorf("subject = %q", subject)
	}
	trailers := ParseMessage(message)
	if trailers.App != "ntfy" || trailers.Deployment != 7 || trailers.AppCommit != (core.Commit{Repository: "acme/gitops", SHA: merged}) || trailers.Image != "" || trailers.Digest != "" {
		t.Errorf("trailers = %+v", trailers)
	}

	again, err := f.writer.Stage(t.Context(), promotedStagingTarget(), run, promotedCandidate(merged))
	if err != nil || again.Changed || again.Commit != staged.Commit {
		t.Fatalf("second Stage() = %+v, %v; want the first commit unchanged", again, err)
	}
	if _, err := f.writer.Stage(t.Context(), promotedStagingTarget(), run, promotedCandidate(later)); !errors.Is(err, ErrStagingFileMismatch) {
		t.Fatalf("Stage() of another commit for the same run error = %v, want ErrStagingFileMismatch", err)
	}

	removed, err := f.writer.Unstage(t.Context(), promotedStagingTarget().StagingBranch, StagingPath(run))
	if err != nil || !removed {
		t.Fatalf("Unstage() = %v, %v", removed, err)
	}
	message = f.repo.Commits("doorstep-staging")[0].Message
	if subject, _, _ := strings.Cut(message, "\n"); subject != "unstage(ntfy): acme/gitops@"+merged[:12] {
		t.Errorf("unstage subject = %q", subject)
	}
}

func TestStageIsIdempotentForARun(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, "images: []\n")
	run := core.StagingRun{App: "blog", Deployment: 42, Nonce: "a1b2c3"}
	first, err := f.writer.Stage(t.Context(), stagingTarget(), run, candidate(digestA))
	if err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	f.repo.Seed("main", "apps/blog/other.yaml", "x: 1\n")
	before := f.repo.Commits("doorstep-staging")

	again, err := f.writer.Stage(t.Context(), stagingTarget(), run, candidate(digestA))
	if err != nil || again.Changed || again.Commit != first.Commit {
		t.Fatalf("second Stage() = %+v, %v; want no new commit and the commit that staged it (%s)", again, err, first.Commit.SHA)
	}
	if after := f.repo.Commits("doorstep-staging"); len(after) != len(before) {
		t.Fatalf("second Stage() committed: %d commits, want %d", len(after), len(before))
	}

	other := core.StagingRun{App: "api", Deployment: 43, Nonce: "ffffff"}
	if _, err := f.writer.Stage(t.Context(), stagingTarget(), other, candidate(digestB)); err != nil {
		t.Fatalf("Stage(other) error = %v", err)
	}
	if after := f.repo.Commits("doorstep-staging"); len(after) != len(before)+1 {
		t.Fatalf("staging branch has %d commits, want %d", len(after), len(before)+1)
	}
}

func TestStageRefusesAFileOfAnotherRun(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, "images: []\n")
	run := core.StagingRun{App: "blog", Deployment: 42, Nonce: "a1b2c3"}
	if _, err := f.writer.Stage(t.Context(), stagingTarget(), run, candidate(digestA)); err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	if _, err := f.writer.Stage(t.Context(), stagingTarget(), run, candidate(digestB)); !errors.Is(err, ErrStagingFileMismatch) {
		t.Fatalf("Stage() with another digest error = %v, want ErrStagingFileMismatch", err)
	}
	otherCommit := candidate(digestA)
	otherCommit.Commit.SHA = strings.Repeat("f", 40)
	if _, err := f.writer.Stage(t.Context(), stagingTarget(), run, otherCommit); !errors.Is(err, ErrStagingFileMismatch) {
		t.Fatalf("Stage() with another commit error = %v, want ErrStagingFileMismatch", err)
	}
	f.repo.Commit("doorstep-staging", "hand edit", map[string]string{StagingPath(run): "not json"})
	if _, err := f.writer.Stage(t.Context(), stagingTarget(), run, candidate(digestA)); !errors.Is(err, ErrStagingFileMismatch) {
		t.Fatalf("Stage() over a hand-edited file error = %v, want ErrStagingFileMismatch", err)
	}
}

func TestStageAcceptsAFileWithoutASource(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, "images: []\n")
	run := core.StagingRun{App: "blog", Deployment: 42, Nonce: "a1b2c3"}
	earlier := fmt.Sprintf(`{"app": "blog", "deployment": 42, "nonce": "a1b2c3", "image": {"digest": %q}}`, digestA)
	sha := f.repo.Commit("doorstep-staging", "stage(blog): earlier release", map[string]string{StagingPath(run): earlier})

	staged, err := f.writer.Stage(t.Context(), stagingTarget(), run, candidate(digestA))
	if err != nil || staged.Changed || staged.Commit.SHA != sha {
		t.Fatalf("Stage() over a file without source = %+v, %v; want the existing commit %s", staged, err, sha)
	}
}

func TestUnstageDeletesTheRunFileOnce(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Seed("main", kustomizationPath, "images: []\n")
	run := core.StagingRun{App: "blog", Deployment: 42, Nonce: "a1b2c3"}
	branch := stagingTarget().StagingBranch

	if removed, err := f.writer.Unstage(t.Context(), branch, StagingPath(run)); err != nil || removed {
		t.Fatalf("Unstage() before the branch exists = %v, %v", removed, err)
	}
	if _, err := f.writer.Stage(t.Context(), stagingTarget(), run, candidate(digestA)); err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	removed, err := f.writer.Unstage(t.Context(), branch, StagingPath(run))
	if err != nil || !removed {
		t.Fatalf("Unstage() = %v, %v", removed, err)
	}
	if _, ok := f.repo.File("doorstep-staging", StagingPath(run)); ok {
		t.Fatal("run file still on the staging branch")
	}
	message := f.repo.Commits("doorstep-staging")[0].Message
	if subject, _, _ := strings.Cut(message, "\n"); subject != "unstage(blog): "+blogImage+"@sha256:aaaaaaaaaaaa" {
		t.Errorf("subject = %q", subject)
	}
	if trailers := ParseMessage(message); trailers.Deployment != 42 || trailers.Digest != digestA {
		t.Errorf("trailers = %+v", trailers)
	}

	if removed, err := f.writer.Unstage(t.Context(), branch, StagingPath(run)); err != nil || removed {
		t.Fatalf("second Unstage() = %v, %v", removed, err)
	}
}

func TestUnstageDescribesAFileItCannotParse(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	f.repo.Commit("doorstep-staging", "junk", map[string]string{"staging/blog/leftover.json": "not json"})

	removed, err := f.writer.Unstage(t.Context(), stagingTarget().StagingBranch, "staging/blog/leftover.json")
	if err != nil || !removed {
		t.Fatalf("Unstage() = %v, %v", removed, err)
	}
	message := f.repo.Commits("doorstep-staging")[0].Message
	if subject, _, _ := strings.Cut(message, "\n"); subject != "unstage(blog): leftover" {
		t.Errorf("subject = %q", subject)
	}
}

func TestStagingFilesListsRunFilesOnly(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	branch := stagingTarget().StagingBranch
	if files, err := f.writer.StagingFiles(t.Context(), branch); err != nil || files != nil {
		t.Fatalf("StagingFiles() before the branch exists = %v, %v", files, err)
	}
	f.repo.Commit("doorstep-staging", "files", map[string]string{
		"staging/blog/blog-stage-42-a1b2c3.json": "{}",
		"staging/blog/leftover.json":             "{}",
		"staging/api/api-stage-7-000000.json":    "{}",
		"staging/README.md":                      "",
		"staging/blog/nested/x.json":             "{}",
		"other/blog/blog-stage-1-abcdef.json":    "{}",
	})

	files, err := f.writer.StagingFiles(t.Context(), branch)
	if err != nil {
		t.Fatalf("StagingFiles() error = %v", err)
	}
	var got []string
	for _, file := range files {
		if file.Branch != branch {
			t.Errorf("file %s on branch %v", file.Path, file.Branch)
		}
		entry := file.Path
		if file.Valid {
			entry += " " + file.Run.Environment()
		}
		got = append(got, entry)
	}
	want := []string{
		"staging/api/api-stage-7-000000.json api-stage-7-000000",
		"staging/blog/blog-stage-42-a1b2c3.json blog-stage-42-a1b2c3",
		"staging/blog/leftover.json",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("StagingFiles() = %q, want %q", got, want)
	}
}

func TestStagingRejectsInvalidRequests(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	run := core.StagingRun{App: "blog", Deployment: 42, Nonce: "a1b2c3"}
	targets := map[string]func(*StagingTarget){
		"no owner":            func(s *StagingTarget) { s.Owner = "" },
		"same branch":         func(s *StagingTarget) { s.Branch = "main" },
		"absolute overlay":    func(s *StagingTarget) { s.Overlay = "/apps" },
		"no overlay":          func(s *StagingTarget) { s.Overlay = "" },
		"bad image":           func(s *StagingTarget) { s.ImageRepository = "Not An Image" },
		"bad staging branch":  func(s *StagingTarget) { s.Branch = "a b" },
		"empty gitops branch": func(s *StagingTarget) { s.GitOpsBranch = "" },
	}
	for name, mutate := range targets {
		target := stagingTarget()
		mutate(&target)
		if _, err := f.writer.Stage(t.Context(), target, run, candidate(digestA)); !errors.Is(err, ErrInvalidStagingRequest) {
			t.Errorf("%s: Stage() error = %v", name, err)
		}
	}
	if _, err := f.writer.Stage(t.Context(), stagingTarget(), core.StagingRun{App: "blog", Deployment: 42}, candidate(digestA)); !errors.Is(err, ErrInvalidStagingRequest) {
		t.Errorf("Stage() without a nonce error = %v", err)
	}
	if _, err := f.writer.Stage(t.Context(), stagingTarget(), run, candidate("sha256:nope")); !errors.Is(err, ErrInvalidStagingRequest) {
		t.Errorf("Stage() with a bad digest error = %v", err)
	}
	if _, err := f.writer.Stage(t.Context(), stagingTarget(), run, StagingCandidate{Digest: digestA, Commit: core.Commit{Repository: "acme/blog", SHA: "main"}}); !errors.Is(err, ErrInvalidStagingRequest) {
		t.Errorf("Stage() with a bad commit error = %v", err)
	}
	promotedTargets := map[string]func(*StagingTarget){
		"image":          func(s *StagingTarget) { s.ImageRepository = blogImage },
		"pin source ref": func(s *StagingTarget) { s.PinSourceRef = true },
		"absolute path":  func(s *StagingTarget) { s.Paths = []string{"/kubernetes"} },
		"empty path":     func(s *StagingTarget) { s.Paths = []string{""} },
	}
	for name, mutate := range promotedTargets {
		target := promotedStagingTarget()
		mutate(&target)
		if _, err := f.writer.Stage(t.Context(), target, run, promotedCandidate(appSHA)); !errors.Is(err, ErrInvalidStagingRequest) {
			t.Errorf("promoted %s: Stage() error = %v", name, err)
		}
	}
	for name, c := range map[string]StagingCandidate{
		"digest":       {Digest: digestA, Commit: core.Commit{Repository: "acme/gitops", SHA: appSHA}},
		"another repo": {Commit: core.Commit{Repository: "acme/blog", SHA: appSHA}},
	} {
		if _, err := f.writer.Stage(t.Context(), promotedStagingTarget(), run, c); !errors.Is(err, ErrInvalidStagingRequest) {
			t.Errorf("promoted candidate with %s: Stage() error = %v", name, err)
		}
	}
	for _, p := range []string{"apps/blog/kustomization.yaml", "staging/x.json", "staging/blog/../x.json", "staging/blog/.json"} {
		if _, err := f.writer.Unstage(t.Context(), stagingTarget().StagingBranch, p); !errors.Is(err, ErrInvalidStagingRequest) {
			t.Errorf("Unstage(%s) error = %v", p, err)
		}
	}
	if len(f.repo.Branches()) != 0 {
		t.Fatalf("invalid requests created branches %v", f.repo.Branches())
	}
}

func TestStagePromotedAppNamesTheImagesItPins(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	merged := f.repo.Seed("main", "kubernetes/apps/ntfy/kustomization.yaml", "resources: []\n")
	run := core.StagingRun{App: "ntfy", Deployment: 8, Nonce: "d4e5f6"}
	image := StagingImage{Repository: "registry.example.com/private/worker", Digest: string(newerDigest), Reference: "registry.example.com/private/worker@" + string(newerDigest)}
	candidate := promotedCandidate(merged)
	candidate.Images = []StagingImage{image}
	if _, err := f.writer.Stage(t.Context(), promotedStagingTarget(), run, candidate); err != nil {
		t.Fatalf("Stage: %v", err)
	}
	content, _ := f.repo.File("doorstep-staging", StagingPath(run))
	var got StagingFile
	if err := json.Unmarshal([]byte(content), &got); err != nil {
		t.Fatalf("staging file %q: %v", content, err)
	}
	if !reflect.DeepEqual(got.Images, []StagingImage{image}) || got.Image != (StagingImage{}) {
		t.Errorf("staging file images = %+v, image = %+v; want the promoted image only under images", got.Images, got.Image)
	}

	repinned := candidate
	repinned.Images = []StagingImage{{Repository: image.Repository, Digest: string(pinnedDigest), Reference: image.Repository + "@" + string(pinnedDigest)}}
	if _, err := f.writer.Stage(t.Context(), promotedStagingTarget(), run, repinned); !errors.Is(err, ErrStagingFileMismatch) {
		t.Errorf("Stage() of the same run with other digests error = %v, want ErrStagingFileMismatch", err)
	}

	bad := promotedCandidate(merged)
	bad.Images = []StagingImage{{Repository: image.Repository, Digest: "sha256:short", Reference: image.Repository + "@sha256:short"}}
	if _, err := f.writer.Stage(t.Context(), promotedStagingTarget(), core.StagingRun{App: "ntfy", Deployment: 9, Nonce: "a1a1a1"}, bad); !errors.Is(err, ErrInvalidStagingRequest) {
		t.Errorf("Stage() with a malformed image error = %v, want ErrInvalidStagingRequest", err)
	}
}
