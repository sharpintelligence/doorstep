package pathglob

import (
	"errors"
	"testing"
)

func TestMatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		pattern string
		name    string
		want    bool
	}{
		{"**/*.md", "README.md", true},
		{"**/*.md", "docs/guide/setup.md", true},
		{"**/*.md", "README.mdx", false},
		{"**/*.md", "main.go", false},
		{"*.md", "README.md", true},
		{"*.md", "docs/README.md", false},
		{"docs/**", "docs/index.html", true},
		{"docs/**", "docs/a/b/c.png", true},
		{"docs/**", "cmd/docs/main.go", false},
		{"docs/**", "docsite/index.html", false},
		{"LICENSE", "LICENSE", true},
		{"LICENSE", "sub/LICENSE", false},
		{"LICENSE.*", "LICENSE.txt", true},
		{"LICENSE.*", "LICENSE", false},
		{".github/PULL_REQUEST_TEMPLATE*", ".github/PULL_REQUEST_TEMPLATE.md", true},
		{".github/ISSUE_TEMPLATE/**", ".github/ISSUE_TEMPLATE/bug.yml", true},
		{".github/ISSUE_TEMPLATE/**", ".github/workflows/ci.yml", false},
		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/y/b", true},
		{"a/**/b", "a/x/y/c", false},
		{"**", "anything/at/all", true},
		{"src/?.go", "src/a.go", true},
		{"src/[ab].go", "src/c.go", false},
		{"stacks/db", "stacks/db/compose.yaml", true},
		{"stacks/db", "stacks/db", true},
		{"stacks/db", "stacks/db2/compose.yaml", false},
		{"stacks/db", "other/stacks/db/compose.yaml", false},
		{"stacks/*", "stacks/db/nested/compose.yaml", false},
		{".*", ".github/workflows/ci.yml", false},
		{"*", "stacks/db/compose.yaml", false},
		{"a/**/b", "a/x/b/c", true},
		{"LICENSE", "LICENSE/extra", true},
	}
	for _, tt := range tests {
		if got := Match(tt.pattern, tt.name); got != tt.want {
			t.Errorf("Match(%q, %q) = %v, want %v", tt.pattern, tt.name, got, tt.want)
		}
	}
}

func TestMatchAny(t *testing.T) {
	t.Parallel()

	patterns := []string{"docs/**", "**/*.md"}
	if !MatchAny(patterns, "docs/x.png") || !MatchAny(patterns, "a/README.md") {
		t.Error("MatchAny missed a matching path")
	}
	if MatchAny(patterns, "main.go") || MatchAny(nil, "README.md") {
		t.Error("MatchAny matched a path no pattern covers")
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()

	valid := []string{"**/*.md", "docs/**", "LICENSE", "a/**/b", "**", "src/[a-c]?.go", `\*literal`}
	for _, p := range valid {
		if err := Validate(p); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", p, err)
		}
	}
	invalid := []string{"", "/docs/**", "docs/", "a//b", "./docs", "a/../b", "a**", "docs/**.md", "**/**/*.md", "a/**/**", "[a", "a/[b-", `x\`}
	for _, p := range invalid {
		if err := Validate(p); !errors.Is(err, ErrBadPattern) {
			t.Errorf("Validate(%q) = %v, want ErrBadPattern", p, err)
		}
	}
}
