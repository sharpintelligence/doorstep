package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/pathglob"
)

const (
	MaxDelegatedMergeApprovers  = 10
	MaxDelegatedMergeAuthors    = 10
	MaxDelegatedNeverMergePaths = 50
	MaxDelegatedRepositories    = 50
	MaxDelegatedRepositoryPaths = 100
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

	Repositories []DelegatedRepository `yaml:"repositories"`
}

type DelegatedRepository struct {
	Repo                   RepoName `yaml:"repo"`
	Branch                 string   `yaml:"branch"`
	Paths                  []string `yaml:"paths"`
	RequiredChecks         []string `yaml:"required_checks"`
	Authors                []string `yaml:"authors"`
	NeverMergePaths        []string `yaml:"never_merge_paths"`
	DefaultNeverMergePaths *bool    `yaml:"default_never_merge_paths"`
	Notify                 []string `yaml:"notify"`
}

func (r DelegatedRepository) withDefaults() DelegatedRepository {
	r.Branch = orDefault(r.Branch, DefaultBranch)
	r.Paths = slices.Clone(r.Paths)
	r.RequiredChecks = slices.Clone(r.RequiredChecks)
	r.Authors = slices.Clone(r.Authors)
	r.NeverMergePaths = slices.Clone(r.NeverMergePaths)
	r.Notify = slices.Clone(r.Notify)
	return r
}

func (r DelegatedRepository) PathCovered(path string) bool {
	return pathglob.MatchAny(r.Paths, path)
}

func (r DelegatedRepository) DefaultNeverMergePathsEnabled() bool {
	return r.DefaultNeverMergePaths == nil || *r.DefaultNeverMergePaths
}

func (r DelegatedRepository) AuthorIDs() []int64 {
	return delegatedMergeAuthorIDs(r.Authors)
}

func (d *DelegatedMerge) clone() *DelegatedMerge {
	if d == nil {
		return nil
	}
	out := *d
	out.Approvers = slices.Clone(d.Approvers)
	out.Authors = slices.Clone(d.Authors)
	out.NeverMergePaths = slices.Clone(d.NeverMergePaths)
	out.Repositories = nil
	for _, r := range d.Repositories {
		out.Repositories = append(out.Repositories, r.withDefaults())
	}
	return &out
}

func (d *DelegatedMerge) DefaultNeverMergePathsEnabled() bool {
	return d.DefaultNeverMergePaths == nil || *d.DefaultNeverMergePaths
}

func (d *DelegatedMerge) AuthorIDs() []int64 {
	return delegatedMergeAuthorIDs(d.Authors)
}

func delegatedMergeAuthorIDs(authors []string) []int64 {
	var ids []int64
	for _, author := range authors {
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

func validateDelegatedMergeAuthor(author string) error {
	_, err := parseDelegatedMergeAuthor(author)
	return err
}

func validateDelegatedMerge(errs *[]error, c Catalog, notifications map[string]bool) {
	d := c.DelegatedMerge
	if d == nil {
		return
	}
	r := reporter{prefix: "delegated_merge", errs: errs}
	const turnOff = "leave delegated_merge out to turn it off"
	validateDelegates(r, "approvers", d.Approvers, MaxDelegatedMergeApprovers, turnOff, validateDelegatedMergeApprover)
	validateDelegates(r, "authors", d.Authors, MaxDelegatedMergeAuthors, turnOff, validateDelegatedMergeAuthor)
	validatePatterns(r, "never_merge_paths", d.NeverMergePaths, MaxDelegatedNeverMergePaths)
	if len(d.Repositories) == 0 && !slices.ContainsFunc(c.Apps, App.Promoted) {
		r.addf("approvers", "needs at least one promoted app, or an entry in repositories, to merge pull requests for")
	}
	if len(d.Repositories) > MaxDelegatedRepositories {
		r.addf("repositories", "has %d entries, more than the limit of %d", len(d.Repositories), MaxDelegatedRepositories)
	}
	for i, repository := range d.Repositories {
		validateDelegatedRepository(newReporter(errs, "delegated_merge.repositories", i, string(repository.Repo)), repository, c.Apps, notifications)
	}
}

func validateDelegatedRepository(r reporter, d DelegatedRepository, apps []App, notifications map[string]bool) {
	r.check("repo", validateRepo(d.Repo))
	r.check("branch", validateBranch(d.Branch))
	if slices.ContainsFunc(apps, func(a App) bool {
		return strings.EqualFold(string(a.GitOpsRepo()), string(d.Repo)) && a.writesBranch(d.Branch)
	}) {
		r.addf("branch", "%q is a branch doorstep writes itself; a merge into it would bypass the queue and gates", d.Branch)
	}
	if len(d.Paths) == 0 {
		r.addf("paths", "must name the files that may be merged")
	}
	validatePatterns(r, "paths", d.Paths, MaxDelegatedRepositoryPaths)
	if len(d.RequiredChecks) == 0 {
		r.addf("required_checks", "must name at least one check, or nothing proves that a pull request was tested")
	}
	validateRequiredChecks(r, "required_checks", d.RequiredChecks)
	if d.Authors != nil {
		validateDelegates(r, "authors", d.Authors, MaxDelegatedMergeAuthors, "leave it out to use delegated_merge.authors", validateDelegatedMergeAuthor)
	}
	validatePatterns(r, "never_merge_paths", d.NeverMergePaths, MaxDelegatedNeverMergePaths)
	validateNotify(r, d.Notify, notifications)
}

func (a App) writesBranch(branch string) bool {
	top, _, _ := strings.Cut(branch, "/")
	return top == "deploy" || top == "doorstep" || a.Staging.Enabled && a.Staging.Branch == branch
}

func validateDelegates(r reporter, name string, entries []string, limit int, ifUnwanted string, check func(string) error) {
	switch {
	case len(entries) == 0:
		r.addf(name, "must not be empty; %s", ifUnwanted)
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
