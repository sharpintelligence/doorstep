package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	MaxDelegatedMergeApprovers  = 10
	MaxDelegatedMergeAuthors    = 10
	MaxDelegatedNeverMergePaths = 50
)

// BuiltinNeverMergePaths covers GitHub's own configuration and every path with a segment that names doorstep.
var BuiltinNeverMergePaths = []string{
	".github/**",
	"**/*[Dd]oorstep*/**",
}

type DelegatedMerge struct {
	Approvers              []string `yaml:"approvers"`
	Authors                []string `yaml:"authors"`
	NeverMergePaths        []string `yaml:"never_merge_paths"`
	DefaultNeverMergePaths *bool    `yaml:"default_never_merge_paths"`
}

func (d *DelegatedMerge) clone() *DelegatedMerge {
	if d == nil {
		return nil
	}
	out := *d
	out.Approvers = slices.Clone(d.Approvers)
	out.Authors = slices.Clone(d.Authors)
	out.NeverMergePaths = slices.Clone(d.NeverMergePaths)
	return &out
}

func (d *DelegatedMerge) NeverMergePatterns() []string {
	var patterns []string
	if d.DefaultNeverMergePaths == nil || *d.DefaultNeverMergePaths {
		patterns = slices.Clone(BuiltinNeverMergePaths)
	}
	return append(patterns, d.NeverMergePaths...)
}

func (d *DelegatedMerge) AuthorIDs() []int64 {
	var ids []int64
	for _, author := range d.Authors {
		if id, err := parseDelegatedMergeAuthor(author); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

func parseDelegatedMergeAuthor(author string) (int64, error) {
	id, err := parseGitHubUser(author)
	if err == nil && id == 0 {
		err = errors.New("the numeric GitHub user ID must not be 0")
	}
	return id, err
}

func validateDelegatedMergeApprover(approver string) error {
	name, ok := strings.CutPrefix(approver, string(core.ActorToken)+":")
	if !ok {
		return fmt.Errorf("%q must be %s:<name>; only API tokens can approve", approver, core.ActorToken)
	}
	return core.Actor{Kind: core.ActorToken, ID: name}.Validate()
}

func validateDelegatedMerge(errs *[]error, c Catalog) {
	d := c.DelegatedMerge
	if d == nil {
		return
	}
	r := reporter{prefix: "delegated_merge", errs: errs}
	validateDelegates(r, "approvers", d.Approvers, MaxDelegatedMergeApprovers, validateDelegatedMergeApprover)
	validateDelegates(r, "authors", d.Authors, MaxDelegatedMergeAuthors, func(author string) error {
		_, err := parseDelegatedMergeAuthor(author)
		return err
	})
	validatePatterns(r, "never_merge_paths", d.NeverMergePaths, MaxDelegatedNeverMergePaths)
	for i, approver := range d.Approvers {
		name, _ := strings.CutPrefix(approver, string(core.ActorToken)+":")
		for _, t := range c.APITokens {
			if t.Name == name && t.Role != string(core.RoleViewer) {
				r.addf(fmt.Sprintf("approvers[%d]", i), "api_tokens gives %s the role %q; an approver must have the role %s", name, t.Role, core.RoleViewer)
			}
		}
	}
	if !slices.ContainsFunc(c.Apps, App.Promoted) {
		r.addf("approvers", "needs at least one promoted app to merge pull requests for")
	}
}

func validateDelegates(r reporter, name string, entries []string, limit int, check func(string) error) {
	switch {
	case len(entries) == 0:
		r.addf(name, "must not be empty; leave delegated_merge out to turn it off")
	case len(entries) > limit:
		r.addf(name, "has %d entries, more than the limit of %d", len(entries), limit)
	}
	seen := make(map[string]bool, len(entries))
	for i, entry := range entries {
		field := fmt.Sprintf("%s[%d]", name, i)
		if err := check(entry); err != nil {
			r.check(field, err)
			continue
		}
		if seen[entry] {
			r.addf(field, "duplicate entry %q", entry)
		}
		seen[entry] = true
	}
}
