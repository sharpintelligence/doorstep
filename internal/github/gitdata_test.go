package github

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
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

func TestListTree(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		body    any
		want    []TreeEntry
		wantErr error
	}{
		{
			name:   "entries",
			status: http.StatusOK,
			body: map[string]any{"tree": []map[string]string{
				{"path": "staging", "type": "tree", "sha": "t1"},
				{"path": "staging/blog/blog-stage-1-abcdef.json", "type": "blob", "sha": "b1"},
			}},
			want: []TreeEntry{
				{Path: "staging", Type: "tree", SHA: "t1"},
				{Path: "staging/blog/blog-stage-1-abcdef.json", Type: "blob", SHA: "b1"},
			},
		},
		{name: "empty", status: http.StatusOK, body: map[string]any{"tree": []any{}}, want: []TreeEntry{}},
		{name: "truncated", status: http.StatusOK, body: map[string]any{"tree": []any{}, "truncated": true}, wantErr: ErrTreeTruncated},
		{name: "missing", status: http.StatusNotFound, body: map[string]string{"message": "Not Found"}, wantErr: ErrRefNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			var query string
			f.srv.Handle("GET /repos/acme/gitops/git/trees/{ref...}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query = r.PathValue("ref") + "?" + r.URL.RawQuery
				githubtest.WriteJSON(w, tt.status, tt.body)
			}))
			got, err := f.repo(t).ListTree(t.Context(), "doorstep-staging")
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ListTree() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr == nil && !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ListTree() = %v, want %v", got, tt.want)
			}
			if query != "doorstep-staging?recursive=1" {
				t.Errorf("request = %s", query)
			}
		})
	}
}

func TestDeleteFile(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	var got map[string]string
	f.srv.Handle("DELETE /repos/acme/gitops/contents/{path...}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			githubtest.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		got["path"] = r.PathValue("path")
		githubtest.WriteJSON(w, http.StatusOK, map[string]any{"commit": map[string]string{"sha": "c0ffee"}})
	}))
	repo := f.repo(t)
	sha, err := repo.DeleteFile(t.Context(), DeleteFileRequest{Path: "staging/a.json", Branch: "doorstep-staging", Message: "unstage", SHA: "blob1"})
	if err != nil || sha != "c0ffee" {
		t.Fatalf("DeleteFile() = %q, %v", sha, err)
	}
	want := map[string]string{"path": "staging/a.json", "branch": "doorstep-staging", "message": "unstage", "sha": "blob1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("request = %v, want %v", got, want)
	}

	tests := []struct {
		name string
		req  DeleteFileRequest
		want string
	}{
		{name: "bad path", req: DeleteFileRequest{Path: "../a", Branch: "b", Message: "m", SHA: "s"}, want: "invalid"},
		{name: "no message", req: DeleteFileRequest{Path: "a", Branch: "b", SHA: "s"}, want: "message"},
		{name: "no sha", req: DeleteFileRequest{Path: "a", Branch: "b", Message: "m"}, want: "sha"},
	}
	for _, tt := range tests {
		if _, err := repo.DeleteFile(t.Context(), tt.req); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: DeleteFile() error = %v, want it to mention %q", tt.name, err, tt.want)
		}
	}
}
