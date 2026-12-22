package config

import (
	"fmt"
	"strings"
	"testing"
)

func TestAPITokensValidation(t *testing.T) {
	t.Parallel()

	var many strings.Builder
	for i := range MaxAPITokens + 1 {
		fmt.Fprintf(&many, "  - {name: t%d, role: viewer, sha256_file: /run/t%d}\n", i, i)
	}
	tests := []struct {
		name    string
		tokens  string
		wantErr []string
	}{
		{name: "valid", tokens: "  - {name: reviewer, role: viewer, sha256_file: /var/run/secrets/doorstep/reviewer.sha256}\n  - {name: ci.e2e, role: admin, sha256_file: /run/ci}\n"},
		{name: "bad name", tokens: "  - {name: CI, role: viewer, sha256_file: /run/ci}\n", wantErr: []string{"api_tokens[0] (CI): name: invalid token name"}},
		{name: "empty name", tokens: "  - {role: viewer, sha256_file: /run/ci}\n", wantErr: []string{"api_tokens[0]: name: invalid token name"}},
		{name: "duplicate", tokens: "  - {name: ci, role: viewer, sha256_file: /run/a}\n  - {name: ci, role: admin, sha256_file: /run/b}\n", wantErr: []string{"api_tokens[1] (ci): name: duplicate of api_tokens[0]"}},
		{name: "bad role", tokens: "  - {name: ci, role: root, sha256_file: /run/ci}\n", wantErr: []string{`role: unknown role "root"`}},
		{name: "no role", tokens: "  - {name: ci, sha256_file: /run/ci}\n", wantErr: []string{"role: unknown role"}},
		{name: "relative file", tokens: "  - {name: ci, role: viewer, sha256_file: ci.sha256}\n", wantErr: []string{`sha256_file: "ci.sha256" must be an absolute path`}},
		{name: "no file", tokens: "  - {name: ci, role: viewer}\n", wantErr: []string{"sha256_file: required"}},
		{name: "too many", tokens: many.String(), wantErr: []string{fmt.Sprintf("api_tokens: has %d entries, more than the limit of %d", MaxAPITokens+1, MaxAPITokens)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			file, err := Parse(strings.NewReader("api_tokens:\n" + tt.tokens))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			assertErrorContains(t, file.Catalog().Validate(), tt.wantErr)
		})
	}
}

func TestAPITokensFileIsNotReadAtValidation(t *testing.T) {
	t.Parallel()

	file, err := Parse(strings.NewReader("api_tokens:\n  - {name: ci, role: deployer, sha256_file: /nonexistent/ci.sha256}\n"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	catalog := file.Catalog()
	if err := catalog.Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
	if err := catalog.CheckSecrets(envFrom(nil), ReadSecretFile); err != nil {
		t.Errorf("CheckSecrets: %v", err)
	}
}

func TestAPITokensRejectUnknownFields(t *testing.T) {
	t.Parallel()

	if _, err := Parse(strings.NewReader("api_tokens:\n  - {name: ci, role: viewer, sha256_file: /run/ci, token: x}\n")); err == nil {
		t.Error("Parse accepted an unknown field")
	}
}
