package gitops

import (
	"testing"
)

func TestChangedPath(t *testing.T) {
	t.Parallel()

	f := newFixture(t, Options{})
	shop := f.srv.AddRepo("acme", "shop", installationID)
	base := shop.Seed("main", "api/cmd/main.go", "1")
	base2 := shop.Commit("main", "more", map[string]string{"web/index.html": "1", "go.mod": "1"})
	web := shop.Commit("main", "web only", map[string]string{"web/index.html": "2"})
	nested := shop.Commit("main", "deep in api", map[string]string{"api/cmd/main.go": "2"})
	reverted := shop.Commit("main", "back again", map[string]string{"api/cmd/main.go": "1"})

	tests := []struct {
		name, base, head string
		paths            []string
		want             string
	}{
		{name: "another directory changed", base: base2, head: web, paths: []string{"api", "go.mod"}},
		{name: "the directory changed", base: base2, head: web, paths: []string{"api", "web"}, want: "web"},
		{name: "a nested file changed", base: web, head: nested, paths: []string{"go.mod", "api"}, want: "api"},
		{name: "one file", base: web, head: nested, paths: []string{"api/cmd/main.go"}, want: "api/cmd/main.go"},
		{name: "changed and changed back", base: web, head: reverted, paths: []string{"api"}},
		{name: "an earlier commit", base: reverted, head: base2, paths: []string{"api"}},
		{name: "missing before", base: base, head: base2, paths: []string{"go.mod"}, want: "go.mod"},
		{name: "missing in both", base: base2, head: web, paths: []string{"ap"}, want: "ap"},
		{name: "below a file", base: base2, head: web, paths: []string{"go.mod/x"}, want: "go.mod/x"},
	}
	for _, tt := range tests {
		got, err := f.writer.ChangedPath(t.Context(), "acme/shop", tt.base, tt.head, tt.paths)
		if err != nil || got != tt.want {
			t.Errorf("%s: ChangedPath() = %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
	if _, err := f.writer.ChangedPath(t.Context(), "acme/shop", appSHA, web, []string{"api"}); err == nil {
		t.Error("ChangedPath() from a commit GitHub does not have succeeded")
	}
	for _, m := range f.srv.Mints() {
		if m.Permissions["contents"] != "read" {
			t.Errorf("token for %v has %v, want only read access to the application repository", m.Repositories, m.Permissions)
		}
	}
}
