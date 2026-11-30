package config

import (
	"slices"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/pathglob"
)

func TestSourceIgnorePatterns(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		src  Source
		want []string
	}{
		{name: "defaults", want: BuiltinIgnorePaths},
		{
			name: "extra paths add to the defaults",
			src:  Source{IgnorePaths: []string{"examples/**", "docs/**"}},
			want: append(slices.Clone(BuiltinIgnorePaths), "examples/**"),
		},
		{
			name: "defaults dropped",
			src:  Source{IgnorePaths: []string{"examples/**"}, DefaultIgnorePaths: new(false)},
			want: []string{"examples/**"},
		},
		{name: "nothing ignored", src: Source{DefaultIgnorePaths: new(false)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.src.IgnorePatterns(); !slices.Equal(got, tt.want) {
				t.Errorf("IgnorePatterns() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuiltinIgnorePathsAreValidAndSafe(t *testing.T) {
	t.Parallel()

	for _, p := range BuiltinIgnorePaths {
		if err := pathglob.Validate(p); err != nil {
			t.Errorf("built-in ignore path %q: %v", p, err)
		}
	}
	for _, name := range []string{".github/workflows/ci.yml", ".dockerignore", "Dockerfile", "go.mod", "cmd/doorstep/main.go"} {
		if pathglob.MatchAny(BuiltinIgnorePaths, name) {
			t.Errorf("built-in ignore paths match %q, which can change the image", name)
		}
	}
	for _, name := range []string{"README.md", "docs/decisions/0001-go-and-core-design.md", "LICENSE", ".github/CODEOWNERS"} {
		if !pathglob.MatchAny(BuiltinIgnorePaths, name) {
			t.Errorf("built-in ignore paths miss %q", name)
		}
	}
}
