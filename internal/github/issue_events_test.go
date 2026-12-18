package github

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/github/githubtest"
)

func TestBaseChanged(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		total int
		at    int
		event string
		want  bool
	}{
		{name: "no events"},
		{name: "other events", total: 3, at: -1},
		{name: "changed by a person", total: 3, at: 1, event: "base_ref_changed", want: true},
		{name: "changed by GitHub", total: 3, at: 2, event: "automatic_base_change_succeeded", want: true},
		{name: "on a later page", total: 150, at: 140, event: "base_ref_changed", want: true},
		{name: "full page without it", total: 100, at: -1},
		{name: "too many to read", total: 5000, at: -1, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.srv.Install("acme", "events", 9)
			f.srv.Handle("GET /repos/acme/events/issues/7/events", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				size, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
				out := []map[string]string{}
				for i := (page - 1) * size; i < min(page*size, tt.total); i++ {
					event := "labeled"
					if i == tt.at {
						event = tt.event
					}
					out = append(out, map[string]string{"event": event})
				}
				githubtest.WriteJSON(w, http.StatusOK, out)
			}))
			repo, err := f.app.Repo(t.Context(), "acme", "events", WriteGitOps)
			if err != nil {
				t.Fatalf("Repo: %v", err)
			}
			if got, err := repo.BaseChanged(t.Context(), 7); err != nil || got != tt.want {
				t.Errorf("BaseChanged = %t, %v, want %t", got, err, tt.want)
			}
		})
	}
}
