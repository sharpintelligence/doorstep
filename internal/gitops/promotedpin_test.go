package gitops

import (
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	pinnedDigest = core.Digest("sha256:" + "aa" + "00000000000000000000000000000000000000000000000000000000000000")
	newerDigest  = core.Digest("sha256:" + "bb" + "00000000000000000000000000000000000000000000000000000000000000")
)

var workerPin = Target{
	App:             "ntfy",
	Owner:           "acme",
	Repo:            "gitops",
	Branch:          "main",
	Dir:             "apps/ntfy",
	ImageRepository: "registry.example.com/private/worker",
	Kustomize:       &KustomizeImage{Name: "registry.example.com/private/worker"},
	Mode:            ModeCommit,
}

func workerKustomization(digest core.Digest) string {
	return "resources:\n  - deployment.yaml\nimages:\n  - name: registry.example.com/private/worker\n    digest: " + string(digest) + "\n"
}

func TestPinFilesAtSetsTheDigestAtACommit(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	at := f.repo.Commit("main", "seed", map[string]string{"apps/ntfy/kustomization.yaml": workerKustomization(pinnedDigest)})
	f.repo.Commit("main", "later", map[string]string{"apps/ntfy/kustomization.yaml": "resources: []\n"})

	pinned, err := f.writer.PinnedAt(t.Context(), workerPin, at)
	if err != nil || pinned.Digest != pinnedDigest || pinned.File != "apps/ntfy/kustomization.yaml" {
		t.Fatalf("PinnedAt() = %+v, %v; want %s", pinned, err, pinnedDigest)
	}
	files, err := f.writer.PinFilesAt(t.Context(), at, []PinEdit{{Target: workerPin, Digest: newerDigest}})
	if err != nil || len(files) != 1 {
		t.Fatalf("PinFilesAt() = %v, %v", files, err)
	}
	file := files[0]
	if file.Path != "apps/ntfy/kustomization.yaml" || string(file.Content) != workerKustomization(newerDigest) {
		t.Errorf("PinFilesAt() = %s %q", file.Path, file.Content)
	}
}

func TestPinnedAtACommitWithoutThePinReportsItMissing(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	at := f.repo.Commit("main", "seed", map[string]string{"apps/other/kustomization.yaml": workerKustomization(pinnedDigest)})
	if _, err := f.writer.PinnedAt(t.Context(), workerPin, at); !errors.Is(err, ErrPinNotFound) {
		t.Fatalf("PinnedAt() error = %v, want ErrPinNotFound", err)
	}
}

func TestUnpinnedIDIgnoresOnlyTheDigest(t *testing.T) {
	t.Parallel()

	a, okA := UnpinnedID([]byte(workerKustomization(pinnedDigest)), workerPin)
	b, okB := UnpinnedID([]byte(workerKustomization(newerDigest)), workerPin)
	if !okA || !okB || a != b {
		t.Fatalf("UnpinnedID differs by digest: %s %v, %s %v", a, okA, b, okB)
	}
	if len(a) != 40 || strings.Trim(a, "0123456789abcdef") != "" {
		t.Errorf("UnpinnedID() = %q, want 40 lowercase hex characters", a)
	}
	changed, _ := UnpinnedID([]byte(strings.Replace(workerKustomization(pinnedDigest), "deployment.yaml", "statefulset.yaml", 1)), workerPin)
	if changed == a {
		t.Error("UnpinnedID() ignores a change beside the digest")
	}
	if _, ok := UnpinnedID([]byte("images: ["), workerPin); ok {
		t.Error("UnpinnedID() accepted a file that does not parse")
	}
	yamlPin := workerPin
	yamlPin.Kustomize = nil
	yamlPin.YAML = &YAMLValue{File: "app.yaml", Path: []string{"image"}, Format: FormatReference}
	x, _ := UnpinnedID([]byte("image: registry.example.com/private/worker@"+string(pinnedDigest)+"\n"), yamlPin)
	y, _ := UnpinnedID([]byte("image: registry.example.com/private/worker@"+string(newerDigest)+"\n"), yamlPin)
	if x != y {
		t.Error("UnpinnedID() of a reference pin differs by digest")
	}
}

func TestPromoteCarriesPinnedFiles(t *testing.T) {
	t.Parallel()

	f := newPromoteFixture(t)
	req := f.request(4, time.Now())
	req.Files = []File{{Path: "apps/ntfy/values.yaml", Content: []byte("tag: v2\ndigest: " + string(newerDigest) + "\n")}}
	req.Images = []string{"registry.example.com/private/worker@" + string(newerDigest)}
	if _, err := f.writer.Promote(t.Context(), req); err != nil {
		t.Fatalf("Promote: %v", err)
	}
	tree, _ := f.repo.Tree("deploy/ntfy")
	want := map[string]string{".github/workflows/ci.yaml": "on: push\n", "apps/ntfy/values.yaml": "tag: v2\ndigest: " + string(newerDigest) + "\n"}
	if !maps.Equal(tree, want) {
		t.Errorf("deploy/ntfy tree = %v, want %v", tree, want)
	}
	main, _ := f.repo.Tree("main")
	if main["apps/ntfy/values.yaml"] != "tag: v2\n" {
		t.Errorf("main changed: %v", main)
	}
	if message := f.repo.Commits("deploy/ntfy")[0].Message; !strings.Contains(message, "\nPin registry.example.com/private/worker@"+string(newerDigest)+".\n") {
		t.Errorf("message does not name the pinned image:\n%s", message)
	}
	again, err := f.writer.Promote(t.Context(), req)
	if err != nil || again.Changed {
		t.Errorf("repeated Promote() = %+v, %v; want the written commit", again, err)
	}
}

func TestPromoteRefusesAPinnedFileUnderWorkflows(t *testing.T) {
	t.Parallel()

	f := newPromoteFixture(t)
	req := f.request(4, time.Now())
	req.Files = []File{{Path: ".github/workflows/ci.yaml", Content: []byte("x")}}
	if _, err := f.writer.Promote(t.Context(), req); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("Promote() error = %v, want ErrInvalidRequest", err)
	}
}

func TestADeployBranchDoesNotOwnAPinCommit(t *testing.T) {
	t.Parallel()

	commit := core.Commit{Repository: "acme/gitops", SHA: strings.Repeat("a", 40)}
	if !ntfyBranch.Owns(Trailers{App: "ntfy", Deployment: 4, AppCommit: commit}) {
		t.Fatal("Owns(promotion trailers) = false")
	}
	if ntfyBranch.Owns(Trailers{App: "ntfy", Deployment: 4, AppCommit: commit, Digest: pinnedDigest}) {
		t.Error("Owns(pin commit trailers) = true, want a pin commit on main never read as a promotion")
	}
}

func TestUnpinnedIDIgnoresEveryImagePinnedInTheFile(t *testing.T) {
	t.Parallel()

	web := workerPin
	web.ImageRepository = "registry.example.com/private/web"
	web.Kustomize = &KustomizeImage{Name: "registry.example.com/private/web"}
	file := func(worker, webDigest core.Digest) []byte {
		return []byte(workerKustomization(worker) + "  - name: registry.example.com/private/web\n    digest: " + string(webDigest) + "\n")
	}
	a, okA := UnpinnedID(file(pinnedDigest, pinnedDigest), workerPin, web)
	b, okB := UnpinnedID(file(newerDigest, newerDigest), workerPin, web)
	if !okA || !okB || a != b {
		t.Fatalf("UnpinnedID differs by the digests of the images it pins: %s %v, %s %v", a, okA, b, okB)
	}
	if only, _ := UnpinnedID(file(pinnedDigest, newerDigest), workerPin); only == a {
		t.Error("UnpinnedID() with one target blanked the other image's digest too")
	}
}

func TestUnpinnedIDSkipsAnImageTheFileDoesNotPinYet(t *testing.T) {
	t.Parallel()

	web := workerPin
	web.ImageRepository = "registry.example.com/private/web"
	web.Kustomize = &KustomizeImage{Name: "registry.example.com/private/web"}
	a, okA := UnpinnedID([]byte(workerKustomization(pinnedDigest)), web, workerPin)
	b, okB := UnpinnedID([]byte(workerKustomization(newerDigest)), web, workerPin)
	if !okA || !okB || a != b {
		t.Fatalf("UnpinnedID with a target the file lacks = %s %v, %s %v; want equal IDs", a, okA, b, okB)
	}
}

func TestPinFilesAtAppliesEveryEditToASharedFile(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	web := workerPin
	web.ImageRepository = "registry.example.com/private/web"
	web.Kustomize = &KustomizeImage{Name: "registry.example.com/private/web"}
	both := func(worker, webDigest core.Digest) string {
		return workerKustomization(worker) + "  - name: registry.example.com/private/web\n    digest: " + string(webDigest) + "\n"
	}
	at := f.repo.Commit("main", "seed", map[string]string{"apps/ntfy/kustomization.yaml": both(pinnedDigest, pinnedDigest)})
	files, err := f.writer.PinFilesAt(t.Context(), at, []PinEdit{{Target: workerPin, Digest: newerDigest}, {Target: web, Digest: newerDigest}})
	if err != nil {
		t.Fatalf("PinFilesAt: %v", err)
	}
	if len(files) != 1 || string(files[0].Content) != both(newerDigest, newerDigest) {
		t.Fatalf("PinFilesAt() = %+v, want one file pinning both images", files)
	}
}

func TestPinnedAtReadsAReferenceWithATag(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	pin := workerPin
	pin.Kustomize = nil
	pin.YAML = &YAMLValue{File: "values.yaml", Path: []string{"image"}, Format: FormatReference}
	at := f.repo.Commit("main", "seed", map[string]string{
		"apps/ntfy/values.yaml": "image: registry.example.com/private/worker:src-0123@" + string(pinnedDigest) + "\n",
	})
	pinned, err := f.writer.PinnedAt(t.Context(), pin, at)
	if err != nil || pinned.Digest != pinnedDigest {
		t.Fatalf("PinnedAt() = %+v, %v; want %s", pinned, err, pinnedDigest)
	}
	other := pin
	other.ImageRepository = "registry.example.com:5000/private/worker"
	at = f.repo.Commit("main", "port", map[string]string{
		"apps/ntfy/values.yaml": "image: registry.example.com:5000/private/worker@" + string(pinnedDigest) + "\n",
	})
	if pinned, err := f.writer.PinnedAt(t.Context(), other, at); err != nil || pinned.Digest != pinnedDigest {
		t.Errorf("PinnedAt() with a registry port = %+v, %v; want %s", pinned, err, pinnedDigest)
	}
	at = f.repo.Commit("main", "port and tag", map[string]string{
		"apps/ntfy/values.yaml": "image: registry.example.com:5000/private/worker:v1@" + string(pinnedDigest) + "\n",
	})
	if pinned, err := f.writer.PinnedAt(t.Context(), other, at); err != nil || pinned.Digest != pinnedDigest {
		t.Errorf("PinnedAt() with a registry port and a tag = %+v, %v; want %s", pinned, err, pinnedDigest)
	}
	at = f.repo.Commit("main", "tag only", map[string]string{
		"apps/ntfy/values.yaml": "image: registry.example.com/private/worker:v1\n",
	})
	if pinned, err := f.writer.PinnedAt(t.Context(), pin, at); err != nil || pinned.Digest != "" {
		t.Errorf("PinnedAt() of a tag without a digest = %+v, %v; want no digest", pinned, err)
	}
}
