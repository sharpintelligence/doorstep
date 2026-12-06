package github

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestGitDataPromotesATree(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	fake := f.srv.AddRepo("acme", "gitops", 9)
	fake.Commit("main", "seed", map[string]string{".github/workflows/ci.yaml": "old\n", "apps/ntfy/values.yaml": "v: 1\n"})
	fake.CreateBranch("deploy/ntfy", "main")
	main := fake.Commit("main", "bump", map[string]string{".github/workflows/ci.yaml": "new\n", "apps/ntfy/values.yaml": "v: 2\n"})
	repo := f.repo(t)
	ctx := t.Context()

	head, err := repo.BranchSHA(ctx, "deploy/ntfy")
	if err != nil {
		t.Fatalf("BranchSHA: %v", err)
	}
	headCommit, err := repo.GitCommit(ctx, head)
	if err != nil {
		t.Fatalf("GitCommit(head): %v", err)
	}
	mainCommit, err := repo.GitCommit(ctx, main)
	if err != nil {
		t.Fatalf("GitCommit(main): %v", err)
	}
	if mainCommit.Message != "bump" || !slices.Equal(mainCommit.Parents, []string{head}) || mainCommit.Committed.IsZero() {
		t.Fatalf("GitCommit(main) = %+v", mainCommit)
	}
	workflows := func(tree string) string {
		t.Helper()
		root, err := repo.Tree(ctx, tree)
		if err != nil {
			t.Fatalf("Tree(%s): %v", tree, err)
		}
		i := slices.IndexFunc(root, func(e TreeEntry) bool { return e.Path == ".github" })
		if i < 0 || root[i].Type != TreeTypeTree || root[i].Mode != TreeModeDirectory {
			t.Fatalf("Tree(%s) = %+v, want a .github directory", tree, root)
		}
		github, err := repo.Tree(ctx, root[i].SHA)
		if err != nil {
			t.Fatalf("Tree(.github): %v", err)
		}
		return github[0].SHA
	}

	tree, err := repo.CreateTree(ctx, mainCommit.Tree, []TreeEntry{{Path: ".github/workflows", Mode: TreeModeDirectory, Type: TreeTypeTree, SHA: workflows(headCommit.Tree)}})
	if err != nil {
		t.Fatalf("CreateTree: %v", err)
	}
	promoted, err := repo.CreateCommit(ctx, "promote(ntfy)", tree, []string{head})
	if err != nil {
		t.Fatalf("CreateCommit: %v", err)
	}
	if err := repo.FastForwardBranch(ctx, "deploy/ntfy", promoted); err != nil {
		t.Fatalf("FastForwardBranch: %v", err)
	}
	got, _ := fake.Tree("deploy/ntfy")
	want := map[string]string{".github/workflows/ci.yaml": "old\n", "apps/ntfy/values.yaml": "v: 2\n"}
	if !maps.Equal(got, want) {
		t.Errorf("deploy/ntfy tree = %v, want %v", got, want)
	}

	removed, err := repo.CreateTree(ctx, mainCommit.Tree, []TreeEntry{{Path: ".github/workflows", Mode: TreeModeDirectory, Type: TreeTypeTree}})
	if err != nil {
		t.Fatalf("CreateTree(remove): %v", err)
	}
	orphan, err := repo.CreateCommit(ctx, "orphan", removed, nil)
	if err != nil {
		t.Fatalf("CreateCommit(orphan): %v", err)
	}
	if files, _ := fake.Tree(orphan); !maps.Equal(files, map[string]string{"apps/ntfy/values.yaml": "v: 2\n"}) {
		t.Errorf("tree without workflows = %v", files)
	}
	if err := repo.FastForwardBranch(ctx, "deploy/ntfy", orphan); !errors.Is(err, ErrNotFastForward) {
		t.Errorf("FastForwardBranch(orphan) error = %v, want ErrNotFastForward", err)
	}
	if err := repo.FastForwardBranch(ctx, "deploy/missing", promoted); !errors.Is(err, ErrRefNotFound) {
		t.Errorf("FastForwardBranch(missing) error = %v, want ErrRefNotFound", err)
	}
	if _, err := repo.GitCommit(ctx, strings.Repeat("f", 40)); !errors.Is(err, ErrCommitNotFound) {
		t.Errorf("GitCommit(unknown) error = %v, want ErrCommitNotFound", err)
	}
	if _, err := repo.GitCommit(ctx, "main"); !errors.Is(err, ErrInvalidCommitSHA) {
		t.Errorf("GitCommit(main) error = %v, want ErrInvalidCommitSHA", err)
	}
}
