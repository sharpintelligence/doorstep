package config

import (
	"fmt"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const MaxAPITokens = 20

type APIToken struct {
	Name       string `yaml:"name"`
	Role       string `yaml:"role"`
	SHA256File string `yaml:"sha256_file"`
}

func validateAPITokens(errs *[]error, tokens []APIToken) {
	if len(tokens) > MaxAPITokens {
		*errs = append(*errs, fmt.Errorf("api_tokens: has %d entries, more than the limit of %d", len(tokens), MaxAPITokens))
	}
	first := make(map[string]int, len(tokens))
	for i, t := range tokens {
		r := newReporter(errs, "api_tokens", i, t.Name)
		if err := core.ValidateTokenName(t.Name); err != nil {
			r.check("name", err)
		} else if j, dup := first[t.Name]; dup {
			r.addf("name", "duplicate of api_tokens[%d]", j)
		} else {
			first[t.Name] = i
		}
		if _, err := core.ParseRole(t.Role); err != nil {
			r.check("role", err)
		}
		if t.SHA256File == "" {
			r.addf("sha256_file", "required")
		} else {
			r.check("sha256_file", validateSecretFile(t.SHA256File))
		}
	}
}
