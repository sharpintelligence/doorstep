package github

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
)

func TestClientCommitRange(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	fake := f.srv.AddRepo("acme", "blog", 9)
	first := fake.Seed("main", "a.txt", "1")
	second := fake.Commit("main", "second\n\nDoorstep-Migration: true", map[string]string{"a.txt": "2"})
	third := fake.Commit("main", "third", map[string]string{"a.txt": "3"})
	fourth := fake.Commit("main", "fourth", map[string]string{"a.txt": "4"})
	client := f.repoClient(t, "acme", "blog")

	tests := []struct {
		name       string
		base, head string
		limit      int
		want       CommitRange
		wantIs     error
		wantStatus int
	}{
		{
			name: "ahead lists commits oldest first", base: first, head: fourth, limit: 50,
			want: CommitRange{Status: ComparisonAhead, Total: 3, Commits: []CommitInfo{
				{SHA: second, Message: "second\n\nDoorstep-Migration: true"}, {SHA: third, Message: "third"}, {SHA: fourth, Message: "fourth"},
			}, Files: []ChangedFile{{Path: "a.txt"}}},
		},
		{
			name: "limit caps the commits but not the total", base: first, head: fourth, limit: 2,
			want: CommitRange{Status: ComparisonAhead, Total: 3, Commits: []CommitInfo{
				{SHA: second, Message: "second\n\nDoorstep-Migration: true"}, {SHA: third, Message: "third"},
			}, Files: []ChangedFile{{Path: "a.txt"}}},
		},
		{name: "identical", base: third, head: third, limit: 50, want: CommitRange{Status: ComparisonIdentical}},
		{name: "behind", base: fourth, head: second, limit: 50, want: CommitRange{Status: ComparisonBehind}},
		{name: "unknown commit", base: first, head: strings.Repeat("f", 40), limit: 50, wantIs: ErrCommitNotFound, wantStatus: http.StatusNotFound},
		{name: "short base", base: "abc", head: fourth, limit: 50, wantIs: ErrInvalidCommitSHA},
		{name: "limit too small", base: first, head: fourth, limit: 0},
		{name: "limit too large", base: first, head: fourth, limit: maxCompareCommits + 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := client.CommitRange(t.Context(), "acme", "blog", tt.base, tt.head, tt.limit)
			wantErr := tt.wantIs != nil || tt.want.Status == ""
			if wantErr {
				if err == nil {
					t.Fatalf("CommitRange = %+v, want an error", got)
				}
				if tt.wantIs != nil && !errors.Is(err, tt.wantIs) {
					t.Errorf("error = %v, want %v", err, tt.wantIs)
				}
				if tt.wantStatus != 0 && !HasStatus(err, tt.wantStatus) {
					t.Errorf("error = %v, want status %d", err, tt.wantStatus)
				}
				return
			}
			if err != nil {
				t.Fatalf("CommitRange: %v", err)
			}
			if got.Status != tt.want.Status || got.Total != tt.want.Total || !slices.Equal(got.Commits, tt.want.Commits) ||
				!slices.Equal(got.Files, tt.want.Files) || got.FilesTruncated {
				t.Errorf("CommitRange = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestClientCommitRangeRejectsBadResponses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body map[string]any
		want string
	}{
		{name: "unknown status", body: map[string]any{"status": "sideways"}, want: `unexpected status "sideways"`},
		{name: "malformed commit SHA", body: map[string]any{"status": "ahead", "total_commits": 1, "commits": []any{map[string]any{"sha": "nope"}}}, want: "invalid commit SHA"},
		{name: "unnamed file", body: map[string]any{"status": "ahead", "files": []any{map[string]any{"status": "added"}}}, want: "a changed file has no name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.srv.Install("acme", "blog", 9)
			f.srv.Handle("GET /repos/acme/blog/compare/{basehead}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("per_page") != "50" {
					githubtest.WriteError(w, http.StatusBadRequest, "per_page")
					return
				}
				githubtest.WriteJSON(w, http.StatusOK, tt.body)
			}))
			sha := strings.Repeat("a", 40)
			_, err := f.repoClient(t, "acme", "blog").CommitRange(t.Context(), "acme", "blog", sha, sha, 50)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("CommitRange error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestClientCommit(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	fake := f.srv.AddRepo("acme", "blog", 9)
	sha := fake.Seed("main", "a.txt", "1")
	client := f.repoClient(t, "acme", "blog")

	got, err := client.Commit(t.Context(), "acme", "blog", sha)
	if err != nil || got != (CommitInfo{SHA: sha, Message: "seed a.txt"}) {
		t.Fatalf("Commit = %+v, %v", got, err)
	}
	if _, err := client.Commit(t.Context(), "acme", "blog", strings.Repeat("e", 40)); !errors.Is(err, ErrCommitNotFound) {
		t.Errorf("Commit of an unknown SHA error = %v, want ErrCommitNotFound", err)
	}
	if _, err := client.Commit(t.Context(), "acme", "blog", "HEAD"); !errors.Is(err, ErrInvalidCommitSHA) {
		t.Errorf("Commit of a ref error = %v, want ErrInvalidCommitSHA", err)
	}
	if _, err := client.Commit(t.Context(), "acme", "../x", sha); !errors.Is(err, ErrInvalidRepository) {
		t.Errorf("Commit of a bad repository error = %v, want ErrInvalidRepository", err)
	}
}

func TestClientCommitRejectsMismatchedSHA(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.srv.Install("acme", "blog", 9)
	f.srv.Handle("GET /repos/acme/blog/commits/{sha}", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		githubtest.WriteJSON(w, http.StatusOK, map[string]any{"sha": strings.Repeat("b", 40), "commit": map[string]string{"message": "x"}})
	}))
	if _, err := f.repoClient(t, "acme", "blog").Commit(t.Context(), "acme", "blog", strings.Repeat("a", 40)); err == nil {
		t.Fatal("Commit accepted a response for another commit")
	}
}

func TestClientCommitPullRequests(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	fake := f.srv.AddRepo("acme", "blog", 9)
	fake.Seed("main", "a.txt", "1")
	merged := fake.Commit("main", "add column (#1)", map[string]string{"a.txt": "2"})
	lonely := fake.Commit("main", "direct push", map[string]string{"a.txt": "3"})
	fake.AddPull(githubtest.PullRequest{Title: "add column", Head: "feature", Base: "main", Merged: true, MergeCommitSHA: merged, Labels: []string{"DB-Migration", "backend"}})
	open := fake.AddPull(githubtest.PullRequest{Title: "follow-up", Head: "follow-up", Base: "release", State: "open", MergeCommitSHA: merged})
	fake.LabelPull(open, "db-migration")
	client := f.repoClient(t, "acme", "blog")

	got, err := client.CommitPullRequests(t.Context(), "acme", "blog", merged)
	if err != nil {
		t.Fatalf("CommitPullRequests: %v", err)
	}
	want := []CommitPullRequest{
		{Number: 1, URL: "https://github.test/acme/blog/pull/1", Title: "add column", Merged: true, MergeCommitSHA: merged, BaseRef: "main", Labels: []string{"DB-Migration", "backend"}},
		{Number: 2, URL: "https://github.test/acme/blog/pull/2", Title: "follow-up", BaseRef: "release", Labels: []string{"db-migration"}},
	}
	if len(got) != len(want) {
		t.Fatalf("CommitPullRequests = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].Number != want[i].Number || got[i].URL != want[i].URL || got[i].Title != want[i].Title || got[i].MergeCommitSHA != want[i].MergeCommitSHA || got[i].Merged != want[i].Merged || got[i].BaseRef != want[i].BaseRef || !slices.Equal(got[i].Labels, want[i].Labels) {
			t.Errorf("pull %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	none, err := client.CommitPullRequests(t.Context(), "acme", "blog", lonely)
	if err != nil || len(none) != 0 {
		t.Errorf("CommitPullRequests of a direct push = %+v, %v", none, err)
	}
	if _, err := client.CommitPullRequests(t.Context(), "acme", "blog", strings.Repeat("e", 40)); !errors.Is(err, ErrCommitNotFound) {
		t.Errorf("CommitPullRequests of an unknown SHA error = %v, want ErrCommitNotFound", err)
	}
	if _, err := client.CommitPullRequests(t.Context(), "acme", "blog", "main"); !errors.Is(err, ErrInvalidCommitSHA) {
		t.Errorf("CommitPullRequests of a ref error = %v, want ErrInvalidCommitSHA", err)
	}
}

func TestClientOpenPullRequests(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	fake := f.srv.AddRepo("acme", "homelab", 9)
	base := fake.Seed("main", "a.txt", "1")
	first := fake.Commit("renovate/ntfy", "bump ntfy", map[string]string{"a.txt": "2"})
	second := fake.Commit("renovate/grafana", "bump grafana", map[string]string{"b.txt": "1"})
	fake.Commit("hotfix", "hotfix", map[string]string{"c.txt": "1"})
	fake.AddPull(githubtest.PullRequest{Title: "bump ntfy", Head: "renovate/ntfy", Base: "main"})
	fake.AddPull(githubtest.PullRequest{Title: "bump grafana", Head: "renovate/grafana", Base: "main"})
	fake.AddPull(githubtest.PullRequest{Title: "release", Head: "hotfix", Base: "release"})
	fake.AddPull(githubtest.PullRequest{Title: "old", Head: "old", Base: "main", Merged: true, MergeCommitSHA: base})
	client := f.repoClient(t, "acme", "homelab")

	got, err := client.OpenPullRequests(t.Context(), "acme", "homelab", "main", 10)
	if err != nil {
		t.Fatalf("OpenPullRequests: %v", err)
	}
	if len(got) != 2 || got[0].Number != 2 || got[0].HeadSHA != second || got[1].Number != 1 || got[1].HeadSHA != first ||
		got[1].BaseRef != "main" || got[1].State != PullStateOpen {
		t.Fatalf("OpenPullRequests = %+v, want #2 at %s and #1 at %s", got, second, first)
	}
	if got, err := client.OpenPullRequests(t.Context(), "acme", "homelab", "main", 1); err != nil || len(got) != 1 || got[0].Number != 2 {
		t.Errorf("OpenPullRequests limited to 1 = %+v, %v", got, err)
	}
	if _, err := client.OpenPullRequests(t.Context(), "acme", "homelab", "", 10); err == nil {
		t.Error("OpenPullRequests without a base succeeded")
	}
}

func TestClientCompareFiles(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	fake := f.srv.AddRepo("acme", "blog", 9)
	first := fake.Seed("main", "main.go", "1")
	docs := fake.Commit("main", "docs", map[string]string{"README.md": "hi", "docs/a.md": "a"})
	code := fake.Commit("main", "code", map[string]string{"main.go": "2"})
	client := f.repoClient(t, "acme", "blog")

	got, err := client.CompareFiles(t.Context(), "acme", "blog", first, code)
	want := []ChangedFile{{Path: "README.md"}, {Path: "docs/a.md"}, {Path: "main.go"}}
	if err != nil || got.Status != ComparisonAhead || got.Truncated || !slices.Equal(got.Files, want) {
		t.Fatalf("CompareFiles = %+v, %v; want ahead with %v", got, err, want)
	}
	if got, err := client.CompareFiles(t.Context(), "acme", "blog", code, docs); err != nil || got.Status != ComparisonBehind {
		t.Errorf("CompareFiles behind = %+v, %v", got, err)
	}
	if _, err := client.CompareFiles(t.Context(), "acme", "blog", first, strings.Repeat("f", 40)); !errors.Is(err, ErrCommitNotFound) {
		t.Errorf("CompareFiles of an unknown commit error = %v, want ErrCommitNotFound", err)
	}
	if _, err := client.CompareFiles(t.Context(), "acme", "blog", "main", code); !errors.Is(err, ErrInvalidCommitSHA) {
		t.Errorf("CompareFiles of a ref error = %v, want ErrInvalidCommitSHA", err)
	}
}

func TestClientCompareFilesResponses(t *testing.T) {
	t.Parallel()

	many := make([]any, MaxCompareFiles)
	for i := range many {
		many[i] = map[string]any{"filename": "f" + strconv.Itoa(i)}
	}
	tests := []struct {
		name          string
		body          map[string]any
		want          FileComparison
		wantFiles     int
		wantTruncated bool
		wantErr       string
	}{
		{
			name: "rename keeps the previous name",
			body: map[string]any{"status": "ahead", "files": []any{map[string]any{"filename": "src/a.md", "previous_filename": "docs/a.md", "status": "renamed"}}},
			want: FileComparison{Status: ComparisonAhead, Files: []ChangedFile{{Path: "src/a.md", PreviousPath: "docs/a.md"}}},
		},
		{
			name: "a full page is truncated", body: map[string]any{"status": "ahead", "files": many},
			want: FileComparison{Status: ComparisonAhead}, wantFiles: MaxCompareFiles, wantTruncated: true,
		},
		{name: "unknown status", body: map[string]any{"status": "sideways"}, wantErr: `unexpected status "sideways"`},
		{name: "nameless file", body: map[string]any{"status": "ahead", "files": []any{map[string]any{"status": "added"}}}, wantErr: "has no name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.srv.Install("acme", "blog", 9)
			f.srv.Handle("GET /repos/acme/blog/compare/{basehead}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("per_page") != "1" {
					githubtest.WriteError(w, http.StatusBadRequest, "per_page")
					return
				}
				githubtest.WriteJSON(w, http.StatusOK, tt.body)
			}))
			sha := strings.Repeat("a", 40)
			got, err := f.repoClient(t, "acme", "blog").CompareFiles(t.Context(), "acme", "blog", sha, sha)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("CompareFiles error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("CompareFiles: %v", err)
			}
			if got.Status != tt.want.Status || got.Truncated != tt.wantTruncated {
				t.Errorf("CompareFiles = %s truncated %v, want %s truncated %v", got.Status, got.Truncated, tt.want.Status, tt.wantTruncated)
			}
			if tt.wantFiles > 0 {
				if len(got.Files) != tt.wantFiles {
					t.Errorf("CompareFiles returned %d files, want %d", len(got.Files), tt.wantFiles)
				}
				return
			}
			if !slices.Equal(got.Files, tt.want.Files) {
				t.Errorf("CompareFiles files = %+v, want %+v", got.Files, tt.want.Files)
			}
		})
	}
}

func TestClientCommitFiles(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	fake := f.srv.AddRepo("acme", "homelab", 9)
	fake.Seed("main", "argocd/Chart.yaml", "1")
	sha := fake.Commit("main", "bump", map[string]string{"argocd/Chart.lock": "2", "ntfy/values.yaml": "3"})
	client := f.repoClient(t, "acme", "homelab")

	got, err := client.CommitFiles(t.Context(), "acme", "homelab", sha)
	want := []ChangedFile{{Path: "argocd/Chart.lock"}, {Path: "ntfy/values.yaml"}}
	if err != nil || got.Truncated || !slices.Equal(got.Files, want) {
		t.Fatalf("CommitFiles = %+v, %v; want %v", got, err, want)
	}
	if _, err := client.CommitFiles(t.Context(), "acme", "homelab", strings.Repeat("e", 40)); !errors.Is(err, ErrCommitNotFound) {
		t.Errorf("CommitFiles of an unknown SHA error = %v, want ErrCommitNotFound", err)
	}
	if _, err := client.CommitFiles(t.Context(), "acme", "homelab", "HEAD"); !errors.Is(err, ErrInvalidCommitSHA) {
		t.Errorf("CommitFiles of a ref error = %v, want ErrInvalidCommitSHA", err)
	}
}

func TestClientPathCommits(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	fake := f.srv.AddRepo("acme", "homelab", 9)
	seed := fake.Seed("main", "apps/ntfy/Chart.yaml", "1")
	fake.Commit("main", "bump traefik", map[string]string{"apps/traefik/Chart.yaml": "2"})
	bump := fake.Commit("main", "bump ntfy\n\nDoorstep-Migration: true", map[string]string{"apps/ntfy/Chart.lock": "3"})
	client := f.repoClient(t, "acme", "homelab")

	got, err := client.PathCommits(t.Context(), "acme", "homelab", bump, "apps/ntfy", MaxPathCommits)
	want := []CommitInfo{{SHA: bump, Message: "bump ntfy\n\nDoorstep-Migration: true"}, {SHA: seed, Message: "seed apps/ntfy/Chart.yaml"}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("PathCommits = %+v, %v; want %+v", got, err, want)
	}
	if _, err := client.PathCommits(t.Context(), "acme", "homelab", strings.Repeat("e", 40), "apps/ntfy", 1); !errors.Is(err, ErrCommitNotFound) {
		t.Errorf("PathCommits from an unknown commit error = %v, want ErrCommitNotFound", err)
	}
	if _, err := client.PathCommits(t.Context(), "acme", "homelab", bump, "apps/ntfy", MaxPathCommits+1); err == nil {
		t.Error("PathCommits accepted a limit above the page size")
	}
}

func TestClientCommitFilesResponses(t *testing.T) {
	t.Parallel()

	sha := strings.Repeat("a", 40)
	many := make([]any, MaxCompareFiles)
	for i := range many {
		many[i] = map[string]any{"filename": "f" + strconv.Itoa(i)}
	}
	tests := []struct {
		name          string
		body          map[string]any
		wantFiles     int
		wantTruncated bool
		wantErr       string
	}{
		{name: "a full page is truncated", body: map[string]any{"sha": sha, "files": many}, wantFiles: MaxCompareFiles, wantTruncated: true},
		{name: "another commit", body: map[string]any{"sha": strings.Repeat("b", 40)}, wantErr: "response names commit"},
		{name: "nameless file", body: map[string]any{"sha": sha, "files": []any{map[string]any{"status": "added"}}}, wantErr: "has no name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.srv.Install("acme", "homelab", 9)
			f.srv.Handle("GET /repos/acme/homelab/commits/{sha}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("per_page") != strconv.Itoa(MaxCompareFiles) {
					githubtest.WriteError(w, http.StatusBadRequest, "per_page")
					return
				}
				githubtest.WriteJSON(w, http.StatusOK, tt.body)
			}))
			got, err := f.repoClient(t, "acme", "homelab").CommitFiles(t.Context(), "acme", "homelab", sha)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("CommitFiles error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || len(got.Files) != tt.wantFiles || got.Truncated != tt.wantTruncated {
				t.Errorf("CommitFiles = %d files truncated %v, %v; want %d truncated %v", len(got.Files), got.Truncated, err, tt.wantFiles, tt.wantTruncated)
			}
		})
	}
}
