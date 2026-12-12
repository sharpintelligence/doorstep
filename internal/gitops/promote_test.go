package gitops

import (
	"errors"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

var ntfyBranch = DeployBranch{App: "ntfy", Repository: "acme/gitops", Main: "main"}

type promoteFixture struct {
	*fixture
	onboarded string
	main      string
}

func newPromoteFixture(t *testing.T) *promoteFixture {
	t.Helper()
	f := newFixture(t, Options{DeploymentURL: func(app string, number core.DeploymentNumber) string {
		return "https://doorstep.example.com" + core.DeploymentPath(app, number)
	}})
	f.repo.Commit("main", "seed", map[string]string{
		".github/workflows/ci.yaml": "on: push\n",
		"apps/ntfy/values.yaml":     "tag: v1\n",
	})
	onboarded, _ := f.repo.BranchSHA("main")
	f.repo.CreateBranch("deploy/ntfy", "main")
	main := f.repo.Commit("main", "bump ntfy", map[string]string{
		".github/workflows/ci.yaml": "on: pull_request\n",
		"apps/ntfy/values.yaml":     "tag: v2\n",
	})
	return &promoteFixture{fixture: f, onboarded: onboarded, main: main}
}

func (f *promoteFixture) request(id core.DeploymentID, since time.Time) PromoteRequest {
	return PromoteRequest{
		Branch:     ntfyBranch,
		Deployment: id,
		Number:     core.DeploymentNumber(id) - 3,
		Kind:       core.KindDeploy,
		AppCommit:  core.Commit{Repository: "acme/gitops", SHA: f.main},
		Since:      since,
	}
}

func TestPromoteWritesAForwardCommit(t *testing.T) {
	t.Parallel()

	f := newPromoteFixture(t)
	since := time.Now()
	res, err := f.writer.Promote(t.Context(), f.request(4, since))
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	head, _ := f.repo.BranchSHA("deploy/ntfy")
	if !res.Changed || res.Commit.SHA != head || res.Commit.Repository != "acme/gitops" {
		t.Fatalf("Promote() = %+v, head %s", res, head)
	}
	if want := (core.Commit{Repository: "acme/gitops", SHA: f.onboarded}); res.Previous != want {
		t.Errorf("Previous = %+v, want %+v", res.Previous, want)
	}
	tree, _ := f.repo.Tree("deploy/ntfy")
	want := map[string]string{".github/workflows/ci.yaml": "on: push\n", "apps/ntfy/values.yaml": "tag: v2\n"}
	if !maps.Equal(tree, want) {
		t.Errorf("deploy/ntfy tree = %v, want %v", tree, want)
	}
	commits := f.repo.Commits("deploy/ntfy")
	if len(commits[0].Parents) != 1 || commits[0].Parents[0] != f.onboarded {
		t.Errorf("parents = %v, want [%s]", commits[0].Parents, f.onboarded)
	}
	message := commits[0].Message
	wantMessage := "promote(ntfy): acme/gitops@" + f.main[:12] + "\n\nPromote acme/gitops@" + f.main + " to ntfy as deployment 1.\n\n" +
		"Doorstep-App: ntfy\nDoorstep-Deployment: 4\nDoorstep-Kind: deploy\nDoorstep-App-Commit: acme/gitops@" + f.main +
		"\nDoorstep-URL: https://doorstep.example.com/apps/ntfy/deployments/1"
	if message != wantMessage {
		t.Errorf("message =\n%s\nwant\n%s", message, wantMessage)
	}

	again, err := f.writer.Promote(t.Context(), f.request(4, since))
	if err != nil {
		t.Fatalf("second Promote: %v", err)
	}
	if again.Changed || again.Commit != res.Commit {
		t.Errorf("second Promote() = %+v, want the existing commit %s unchanged", again, res.Commit.SHA)
	}

	skewed, err := f.writer.Promote(t.Context(), f.request(4, since.Add(30*time.Second)))
	if err != nil || skewed.Changed || skewed.Commit != res.Commit {
		t.Errorf("Promote() with doorstep's clock 30s ahead = %+v, %v; want the existing commit", skewed, err)
	}
	unset := f.request(4, time.Time{})
	if _, err := f.writer.Promote(t.Context(), unset); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("Promote() without Since error = %v, want ErrInvalidRequest", err)
	}

	restored, err := f.writer.Promote(t.Context(), f.request(4, since.Add(time.Hour)))
	if err != nil {
		t.Fatalf("Promote after a restore: %v", err)
	}
	if !restored.Changed || restored.Commit.SHA == res.Commit.SHA {
		t.Errorf("Promote() after a restore = %+v, want a new commit on top of %s", restored, res.Commit.SHA)
	}
	if restored.Previous.SHA != f.main {
		t.Errorf("Previous after a restore = %s, want %s", restored.Previous.SHA, f.main)
	}
}

func TestPromoteReportsTheTrailersOfACommitItAlreadyWrote(t *testing.T) {
	t.Parallel()

	f := newPromoteFixture(t)
	since := time.Now()
	blocked := core.Commit{Repository: "acme/gitops", SHA: f.main}
	request := func(id core.DeploymentID, since time.Time) PromoteRequest {
		req := f.request(id, since)
		req.Blocks = []core.Commit{blocked}
		return req
	}
	want := core.BlockTrailers{BlockedCommits: []core.Commit{blocked}}

	first, err := f.writer.Promote(t.Context(), request(4, since))
	if err != nil || !first.Changed || !first.Carried.IsZero() {
		t.Fatalf("first Promote() = %+v, %v; want a new commit with nothing to report", first, err)
	}
	again, err := f.writer.Promote(t.Context(), request(4, since))
	if err != nil || again.Changed || again.Commit != first.Commit || !reflect.DeepEqual(again.Carried, want) {
		t.Fatalf("second Promote() = %+v, %v; want the first commit carrying %+v", again, err, want)
	}

	other, err := f.writer.Promote(t.Context(), request(5, since))
	if err != nil || !other.Changed || !other.Carried.IsZero() {
		t.Fatalf("Promote() of another deployment = %+v, %v; want a new commit with nothing to report", other, err)
	}
	restored, err := f.writer.Promote(t.Context(), request(5, since.Add(time.Hour)))
	if err != nil || !restored.Changed || !restored.Carried.IsZero() {
		t.Fatalf("Promote() after a restore = %+v, %v; want a new commit with nothing to report", restored, err)
	}
}

func TestPromoteRebuildsWhenTheBranchMoves(t *testing.T) {
	t.Parallel()

	f := newPromoteFixture(t)
	var once sync.Once
	var moved string
	f.hook(func(method, path string) {
		if method == http.MethodPost && strings.HasSuffix(path, "/git/commits") {
			once.Do(func() {
				moved = f.repo.Commit("deploy/ntfy", "track(ntfy): acme/gitops\n\nDoorstep-App: ntfy\nDoorstep-App-Commit: acme/gitops@"+f.onboarded, nil)
			})
		}
	})
	res, err := f.writer.Promote(t.Context(), f.request(5, time.Now()))
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	commits := f.repo.Commits("deploy/ntfy")
	if commits[0].SHA != res.Commit.SHA || commits[0].Parents[0] != moved {
		t.Errorf("head %s with parents %v, want %s on top of %s", commits[0].SHA, commits[0].Parents, res.Commit.SHA, moved)
	}
}

func TestPromoteRefusesAForeignHead(t *testing.T) {
	t.Parallel()

	f := newPromoteFixture(t)
	hotfix := f.repo.Commit("deploy/ntfy", "hotfix", map[string]string{"apps/ntfy/values.yaml": "tag: v1-fixed\n"})
	head, err := f.writer.Head(t.Context(), ntfyBranch)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if !head.Foreign || head.Doorstep || head.SHA != hotfix {
		t.Fatalf("Head() = %+v, want the foreign hotfix %s", head, hotfix)
	}
	req := f.request(6, time.Now())
	if _, err := f.writer.Promote(t.Context(), req); !errors.Is(err, ErrForeignHead) {
		t.Fatalf("Promote() error = %v, want ErrForeignHead", err)
	}
	if _, err := f.writer.Track(t.Context(), ntfyBranch, req.AppCommit); !errors.Is(err, ErrForeignHead) {
		t.Fatalf("Track() error = %v, want ErrForeignHead", err)
	}
	req.BuildOnForeign = true
	res, err := f.writer.Promote(t.Context(), req)
	if err != nil {
		t.Fatalf("Promote(BuildOnForeign): %v", err)
	}
	if res.Previous.SHA != hotfix {
		t.Errorf("Previous = %s, want the hotfix %s", res.Previous.SHA, hotfix)
	}
}

func TestDeployBranchHead(t *testing.T) {
	t.Parallel()

	f := newPromoteFixture(t)
	head, err := f.writer.Head(t.Context(), ntfyBranch)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if head.Foreign || head.Doorstep || head.Carries.SHA != f.onboarded {
		t.Errorf("Head() at the onboarding commit = %+v", head)
	}
	if _, err := f.writer.Head(t.Context(), DeployBranch{App: "grafana", Repository: "acme/gitops", Main: "main"}); !errors.Is(err, ErrNoDeployBranch) {
		t.Errorf("Head(missing) error = %v, want ErrNoDeployBranch", err)
	}
	if _, err := f.writer.Promote(t.Context(), PromoteRequest{Branch: ntfyBranch}); !errors.Is(err, ErrInvalidRequest) {
		t.Errorf("Promote(empty) error = %v, want ErrInvalidRequest", err)
	}
}

func TestDeployBranchHeadMissingFromTheListIsReadAlone(t *testing.T) {
	t.Parallel()

	f := newPromoteFixture(t)
	f.repo.CreateBranch("deploy/api", "main")
	f.repo.LimitMatchingRefs(1)
	head, err := f.writer.Head(t.Context(), ntfyBranch)
	if err != nil || head.Carries.SHA != f.onboarded {
		t.Errorf("Head() of a branch the listing left out = %+v, %v, want the onboarding commit", head, err)
	}
	if _, err := f.writer.Head(t.Context(), DeployBranch{App: "grafana", Repository: "acme/gitops", Main: "main"}); !errors.Is(err, ErrNoDeployBranch) {
		t.Errorf("Head(missing) error = %v, want ErrNoDeployBranch", err)
	}
}

func TestTrackKeepsTheBranchLevel(t *testing.T) {
	t.Parallel()

	f := newPromoteFixture(t)
	main := core.Commit{Repository: "acme/gitops", SHA: f.main}
	written, err := f.writer.Track(t.Context(), ntfyBranch, main)
	if err != nil || !written {
		t.Fatalf("Track() = %v, %v; want a commit", written, err)
	}
	commits := f.repo.Commits("deploy/ntfy")
	want := "track(ntfy): acme/gitops@" + f.main[:12] + "\n\nTrack acme/gitops@" + f.main +
		", which the Argo CD Application of ntfy runs from main.\n\nDoorstep-App: ntfy\nDoorstep-App-Commit: acme/gitops@" + f.main
	if commits[0].Message != want {
		t.Errorf("message =\n%s\nwant\n%s", commits[0].Message, want)
	}
	head, err := f.writer.Head(t.Context(), ntfyBranch)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if !head.Doorstep || head.Carries != main {
		t.Errorf("Head() after Track = %+v", head)
	}
	if written, err := f.writer.Track(t.Context(), ntfyBranch, main); err != nil || written {
		t.Errorf("second Track() = %v, %v; want no commit", written, err)
	}
	if written, err := f.writer.Track(t.Context(), ntfyBranch, core.Commit{Repository: "acme/gitops", SHA: f.onboarded}); err != nil || written {
		t.Errorf("Track(older main commit) = %v, %v; want no commit", written, err)
	}
	newer := f.repo.Commit("main", "bump again", map[string]string{"apps/ntfy/values.yaml": "tag: v3\n"})
	if _, err := f.writer.Promote(t.Context(), f.request(9, time.Now())); err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if _, err := f.writer.Track(t.Context(), ntfyBranch, core.Commit{Repository: "acme/gitops", SHA: newer}); !errors.Is(err, ErrPromoted) {
		t.Errorf("Track() over a promotion error = %v, want ErrPromoted", err)
	}
	if err := f.writer.CreateDeployBranch(t.Context(), ntfyBranch, f.main); err != nil {
		t.Errorf("CreateDeployBranch(existing) = %v, want nil", err)
	}
	grafana := DeployBranch{App: "grafana", Repository: "acme/gitops", Main: "main"}
	if err := f.writer.CreateDeployBranch(t.Context(), grafana, f.main); err != nil {
		t.Fatalf("CreateDeployBranch: %v", err)
	}
	if sha, _ := f.repo.BranchSHA("deploy/grafana"); sha != f.main {
		t.Errorf("deploy/grafana = %s, want %s", sha, f.main)
	}
}

func TestPromoteCarriesWorkflowsBothWays(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		branch map[string]string
		main   map[string]string
		want   map[string]string
	}{
		{
			name:   "deletes workflows the branch never had",
			branch: map[string]string{"apps/ntfy/values.yaml": "tag: v1\n"},
			main:   map[string]string{".github/workflows/ci.yaml": "on: push\n", ".github/CODEOWNERS": "* @owner\n", "apps/ntfy/values.yaml": "tag: v2\n"},
			want:   map[string]string{".github/CODEOWNERS": "* @owner\n", "apps/ntfy/values.yaml": "tag: v2\n"},
		},
		{
			name:   "keeps workflows main deleted",
			branch: map[string]string{".github/workflows/ci.yaml": "on: push\n", "apps/ntfy/values.yaml": "tag: v1\n"},
			main:   map[string]string{"apps/ntfy/values.yaml": "tag: v2\n"},
			want:   map[string]string{".github/workflows/ci.yaml": "on: push\n", "apps/ntfy/values.yaml": "tag: v2\n"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, Options{})
			f.repo.Commit("deploy/ntfy", "onboard", tt.branch)
			mainSHA := f.repo.Commit("main", "bump", tt.main)
			res, err := f.writer.Promote(t.Context(), PromoteRequest{
				Branch: ntfyBranch, Deployment: 1, Kind: core.KindDeploy, BuildOnForeign: true,
				AppCommit: core.Commit{Repository: "acme/gitops", SHA: mainSHA}, Since: time.Now(),
			})
			if err != nil {
				t.Fatalf("Promote: %v", err)
			}
			if tree, _ := f.repo.Tree(res.Commit.SHA); !maps.Equal(tree, tt.want) {
				t.Errorf("tree = %v, want %v", tree, tt.want)
			}
		})
	}
}

func TestPromoteRollsBackWithAForwardCommit(t *testing.T) {
	t.Parallel()

	f := newPromoteFixture(t)
	since := time.Now()
	bad := core.Commit{Repository: "acme/gitops", SHA: f.main}
	if _, err := f.writer.Promote(t.Context(), f.request(4, since)); err != nil {
		t.Fatalf("Promote: %v", err)
	}
	promoted, _ := f.repo.BranchSHA("deploy/ntfy")
	rollbackOf := core.DeploymentID(4)
	rollback := PromoteRequest{
		Branch:           ntfyBranch,
		Deployment:       5,
		Number:           2,
		Kind:             core.KindRollback,
		AppCommit:        core.Commit{Repository: "acme/gitops", SHA: f.onboarded},
		RollbackOf:       &rollbackOf,
		RollbackOfNumber: 1,
		Blocks:           []core.Commit{bad},
		Since:            since,
	}
	res, err := f.writer.Promote(t.Context(), rollback)
	if err != nil {
		t.Fatalf("Promote rollback: %v", err)
	}
	head, _ := f.repo.BranchSHA("deploy/ntfy")
	if !res.Changed || res.Commit.SHA != head || res.Previous != bad {
		t.Fatalf("Promote(rollback) = %+v, head %s", res, head)
	}
	commits := f.repo.Commits("deploy/ntfy")
	if commits[0].Parents[0] != promoted {
		t.Errorf("rollback parent = %s, want the promotion %s", commits[0].Parents[0], promoted)
	}
	tree, _ := f.repo.Tree("deploy/ntfy")
	if want := map[string]string{".github/workflows/ci.yaml": "on: push\n", "apps/ntfy/values.yaml": "tag: v1\n"}; !maps.Equal(tree, want) {
		t.Errorf("deploy/ntfy tree = %v, want %v", tree, want)
	}
	wantMessage := "rollback(ntfy): acme/gitops@" + f.onboarded[:12] + "\n\nRoll ntfy back to acme/gitops@" + f.onboarded + " as deployment 2, reverting deployment 1.\n\n" +
		"Doorstep-App: ntfy\nDoorstep-Deployment: 5\nDoorstep-Kind: rollback\nDoorstep-App-Commit: acme/gitops@" + f.onboarded +
		"\nDoorstep-Rollback-Of: 4\nDoorstep-Block: acme/gitops@" + f.main + "\nDoorstep-URL: https://doorstep.example.com/apps/ntfy/deployments/2"
	if commits[0].Message != wantMessage {
		t.Errorf("message =\n%s\nwant\n%s", commits[0].Message, wantMessage)
	}
	if got := ParseMessage(commits[0].Message); len(got.BlockCommits) != 1 || got.BlockCommits[0] != bad || len(got.Blocks) != 0 {
		t.Errorf("parsed blocks = %+v %+v, want %s", got.Blocks, got.BlockCommits, bad.SHA)
	}

	again := rollback
	again.Deployment = 6
	same, err := f.writer.Promote(t.Context(), again)
	if err != nil {
		t.Fatalf("Promote a second rollback: %v", err)
	}
	if same.Changed || same.Commit.SHA != head {
		t.Errorf("Promote(rollback to the carried tree) = %+v, want no commit and the head %s", same, head)
	}

	fresh := rollback
	fresh.Deployment, fresh.AlwaysCommit = 7, true
	written, err := f.writer.Promote(t.Context(), fresh)
	if err != nil {
		t.Fatalf("Promote a rollback that always commits: %v", err)
	}
	newHead, _ := f.repo.BranchSHA("deploy/ntfy")
	if !written.Changed || written.Commit.SHA != newHead || newHead == head {
		t.Errorf("Promote(rollback to the carried tree, always committing) = %+v, want a new commit on top of %s", written, head)
	}
	if tree, _ := f.repo.Tree("deploy/ntfy"); !maps.Equal(tree, map[string]string{".github/workflows/ci.yaml": "on: push\n", "apps/ntfy/values.yaml": "tag: v1\n"}) {
		t.Errorf("deploy/ntfy tree after an always-committed rollback = %v, want the carried tree", tree)
	}
}

func TestAnotherAppsPinCommitIsAnOrdinaryMainCommit(t *testing.T) {
	t.Parallel()

	f := newPromoteFixture(t)
	rollbackOf := core.DeploymentID(63)
	selfPin, err := Trailers{
		App:            "doorstep",
		Deployment:     64,
		Kind:           core.KindRollback,
		AppCommit:      core.Commit{Repository: "acme/gitops", SHA: f.main},
		RollbackOf:     rollbackOf,
		BlockCommits:   []core.Commit{{Repository: "acme/gitops", SHA: f.onboarded}},
		UnblockCommits: []core.Commit{{Repository: "acme/gitops", SHA: f.main}},
	}.Format()
	if err != nil {
		t.Fatalf("Format: %v", err)
	}
	pin := f.repo.Commit("main", "rollback(doorstep): pin\n\n"+selfPin, map[string]string{"apps/doorstep/kustomization.yaml": "digest: a\n"})
	atPin := core.Commit{Repository: "acme/gitops", SHA: pin}
	branch := func(t *testing.T, app string) DeployBranch {
		t.Helper()
		b := DeployBranch{App: app, Repository: "acme/gitops", Main: "main"}
		if err := f.writer.CreateDeployBranch(t.Context(), b, pin); err != nil {
			t.Fatalf("CreateDeployBranch: %v", err)
		}
		return b
	}

	grafana := branch(t, "grafana")
	head, err := f.writer.Head(t.Context(), grafana)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if want := (DeployHead{SHA: pin, Tree: head.Tree, Carries: atPin, Committed: head.Committed}); !reflect.DeepEqual(head, want) {
		t.Errorf("Head() at another app's pin commit = %+v, want %+v", head, want)
	}
	newer := core.Commit{Repository: "acme/gitops", SHA: f.repo.Commit("main", "bump grafana", map[string]string{"apps/grafana/values.yaml": "tag: v2\n"})}
	written, err := f.writer.Track(t.Context(), grafana, newer)
	if err != nil || !written {
		t.Fatalf("Track() = %v, %v; want a commit keeping the branch level", written, err)
	}
	if commits := f.repo.Commits("deploy/grafana"); commits[0].Parents[0] != pin {
		t.Errorf("track commit parents = %v, want %s", commits[0].Parents, pin)
	}

	promote := f.request(64, time.Now())
	promote.Branch = branch(t, "loki")
	res, err := f.writer.Promote(t.Context(), promote)
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if !res.Changed || res.Commit.SHA == pin || res.Previous != atPin || !reflect.DeepEqual(res.Carried, core.BlockTrailers{}) {
		t.Errorf("Promote() from another app's pin commit = %+v, want a new commit on top of %s", res, pin)
	}

	rollback := f.request(64, time.Now())
	rollback.Branch = branch(t, "tempo")
	rollback.Kind, rollback.RollbackOf, rollback.AppCommit = core.KindRollback, &rollbackOf, core.Commit{Repository: "acme/gitops", SHA: f.onboarded}
	res, err = f.writer.Promote(t.Context(), rollback)
	if err != nil {
		t.Fatalf("Promote rollback: %v", err)
	}
	if !res.Changed || res.Previous != atPin {
		t.Errorf("Promote(rollback) from another app's pin commit = %+v, want a new commit with previous %s", res, pin)
	}
}
