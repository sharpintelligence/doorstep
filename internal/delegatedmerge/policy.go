package delegatedmerge

import (
	"slices"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/pathglob"
)

const webFlowLogin = "web-flow"

type policy struct {
	approvers      []string
	authors        []int64
	neverMerge     []string
	protectDefault bool
	apps           []config.App
	repositories   []config.DelegatedRepository
}

// scope is what a pull request can touch, or does touch: promoted apps, entries of delegated_merge.repositories, and the
// image apps that doorstep builds deployments of from the same branch. pinned are the image apps whose pins are on it.
type scope struct {
	promoted     []config.App
	repositories []config.DelegatedRepository
	imageApps    []config.App
	pinned       []config.App
}

func newPolicy(catalog config.Catalog) policy {
	settings := catalog.DelegatedMerge
	return policy{
		approvers:      slices.Clone(settings.Approvers),
		authors:        settings.AuthorIDs(),
		neverMerge:     slices.Clone(settings.NeverMergePaths),
		protectDefault: settings.DefaultNeverMergePathsEnabled(),
		apps:           slices.Clone(catalog.Apps),
		repositories:   slices.Clone(settings.Repositories),
	}
}

func (p policy) checkApprover(actor core.Actor, role core.Role) error {
	if actor.Kind != core.ActorToken || !slices.Contains(p.approvers, actor.String()) {
		return refuse(CodeForbidden, "%s is not an approver of delegated merges", actor)
	}
	if role != core.RoleViewer {
		return refuse(CodeForbidden, "approver %s has role %s; an approver must have role %s, so that it can do nothing but approve", actor, role, core.RoleViewer)
	}
	return nil
}

func (p policy) scopeOf(repository string) scope {
	var s scope
	for _, app := range p.apps {
		switch {
		case !strings.EqualFold(string(app.Source.Repo), repository):
		case app.Promoted():
			s.promoted = append(s.promoted, app)
		default:
			s.imageApps = append(s.imageApps, app)
		}
		if !app.Promoted() && strings.EqualFold(string(app.GitOps.Repo), repository) {
			s.pinned = append(s.pinned, app)
		}
	}
	for _, entry := range p.repositories {
		if strings.EqualFold(string(entry.Repo), repository) {
			s.repositories = append(s.repositories, entry)
		}
	}
	return s
}

func (s scope) empty() bool {
	return len(s.promoted) == 0 && len(s.repositories) == 0
}

func (s scope) repository() config.RepoName {
	if len(s.promoted) > 0 {
		return s.promoted[0].Source.Repo
	}
	return s.repositories[0].Repo
}

func (s scope) following(branch string) scope {
	follows := func(app config.App) bool { return app.Source.Branch == branch }
	return scope{
		promoted:     filter(s.promoted, follows),
		repositories: filter(s.repositories, func(entry config.DelegatedRepository) bool { return entry.Branch == branch }),
		imageApps:    filter(s.imageApps, follows),
		pinned:       filter(s.pinned, func(app config.App) bool { return app.GitOps.Branch == branch }),
	}
}

func filter[T any](items []T, keep func(T) bool) []T {
	var kept []T
	for _, item := range items {
		if keep(item) {
			kept = append(kept, item)
		}
	}
	return kept
}

func (s scope) appNames() []string {
	names := make([]string, 0, len(s.promoted))
	for _, app := range s.promoted {
		names = append(names, app.Name)
	}
	return names
}

func (s scope) titleNames() []string {
	names := s.appNames()
	if len(s.repositories) > 0 {
		names = append(names, s.repositories[0].Repo.Name())
	}
	return names
}

func (p policy) authorsOf(entry config.DelegatedRepository) []int64 {
	if len(entry.Authors) > 0 {
		return entry.AuthorIDs()
	}
	return p.authors
}

func (p policy) checkAuthorKnown(s scope, authorID int64) error {
	if len(s.promoted) > 0 && slices.Contains(p.authors, authorID) ||
		slices.ContainsFunc(s.repositories, func(entry config.DelegatedRepository) bool { return slices.Contains(p.authorsOf(entry), authorID) }) {
		return nil
	}
	return refuse(CodeAuthorNotAllowed, "the pull request's author (id:%d) is not in the authors delegated_merge allows here", authorID)
}

func (p policy) checkAuthorOfChange(changed scope, authorID int64) error {
	if len(changed.promoted) > 0 && !slices.Contains(p.authors, authorID) {
		return refuse(CodeAuthorNotAllowed, "the pull request's author (id:%d) is not in delegated_merge.authors, which app %s needs", authorID, changed.promoted[0].Name)
	}
	for _, entry := range changed.repositories {
		if !slices.Contains(p.authorsOf(entry), authorID) {
			return refuse(CodeAuthorNotAllowed, "the pull request's author (id:%d) is not allowed by every delegated_merge.repositories entry that covers its files", authorID)
		}
	}
	return nil
}

func (p policy) changed(s scope, files []github.ChangedFile) (scope, error) {
	apps, entries := map[string]bool{}, make([]bool, len(s.repositories))
	for _, path := range touchedPaths(files) {
		if p.protected(s, path) {
			return scope{}, refuse(CodePathProtected, "%q matches the paths that are never merged on an approver's word", path)
		}
		covered := false
		for _, app := range s.promoted {
			if app.PathCovered(path) {
				covered, apps[app.Name] = true, true
			}
		}
		for i, entry := range s.repositories {
			if entry.PathCovered(path) {
				covered, entries[i] = true, true
			}
		}
		if !covered && len(s.repositories) > 0 {
			return scope{}, refuse(CodePathNotPromoted, "%q is outside the promote.paths of every promoted app and the paths of every delegated_merge.repositories entry for this branch", path)
		}
		if !covered {
			return scope{}, refuse(CodePathNotPromoted, "%q is outside the promote.paths of every promoted app", path)
		}
	}
	out := scope{promoted: filter(s.promoted, func(app config.App) bool { return apps[app.Name] })}
	for i, entry := range s.repositories {
		if entries[i] {
			out.repositories = append(out.repositories, entry)
		}
	}
	if len(out.repositories) > 0 {
		out.imageApps = s.imageApps
	}
	return out, nil
}

// protected applies the listed never-merge paths to every file, and keeps entries off the files doorstep writes pins to.
// The built-in ones are lifted only by all that cover it.
func (p policy) protected(s scope, path string) bool {
	if pathglob.MatchAny(p.neverMerge, path) {
		return true
	}
	lifted := false
	builtin := pathglob.MatchAny(config.BuiltinNeverMergePaths, path)
	for _, entry := range s.repositories {
		if pathglob.MatchAny(entry.NeverMergePaths, path) {
			return true
		}
		if entry.PathCovered(path) && slices.ContainsFunc(s.pinned, func(app config.App) bool { return slices.Contains(app.PinFiles(), path) }) {
			return true
		}
		if builtin && entry.PathCovered(path) {
			if entry.DefaultNeverMergePathsEnabled() {
				return true
			}
			lifted = true
		}
	}
	if lifted && !slices.ContainsFunc(s.promoted, func(app config.App) bool { return app.PathCovered(path) }) {
		return false
	}
	return builtin && p.protectDefault
}

func changesWorkflows(files []github.ChangedFile) bool {
	return slices.ContainsFunc(touchedPaths(files), func(path string) bool { return strings.HasPrefix(path, config.WorkflowsPath+"/") })
}

func touchedPaths(files []github.ChangedFile) []string {
	var paths []string
	for _, file := range files {
		paths = append(paths, file.Path)
		if file.PreviousPath != "" {
			paths = append(paths, file.PreviousPath)
		}
	}
	return paths
}

func requiredChecks(changed scope) ([]string, error) {
	var required []string
	add := func(checks []string) {
		for _, check := range checks {
			if !slices.Contains(required, check) {
				required = append(required, check)
			}
		}
	}
	for _, app := range changed.promoted {
		if len(app.Source.RequiredChecks) == 0 {
			return nil, refuse(CodeChecksNotConfigured, "app %s names no source.required_checks, so nothing proves the pull request was tested", app.Name)
		}
		add(app.Source.RequiredChecks)
	}
	for _, entry := range changed.repositories {
		add(entry.RequiredChecks)
	}
	return required, nil
}

func checkMigrationTracked(changed scope) error {
	deployed := slices.Concat(changed.promoted, changed.imageApps)
	if len(deployed) == 0 {
		return refuse(CodeMigrationNotTracked, "doorstep deploys nothing this pull request changes, so nothing would read the %s trailer", config.MigrationTrailer)
	}
	for _, app := range deployed {
		if app.Migrations == nil || !app.Migrations.TrailerEnabled() {
			return refuse(CodeMigrationNotTracked, "app %s does not read the %s trailer, so it would not treat this change as hard to roll back; configure its migrations first", app.Name, config.MigrationTrailer)
		}
	}
	return nil
}

func checkCommits(commits []github.CommitInfo, authorID int64) error {
	for _, commit := range commits {
		switch {
		case commit.AuthorID != authorID:
			return refuse(CodeCommitAuthor, "commit %s is not by the pull request's author", commit.SHA)
		case !commit.Verified:
			return refuse(CodeCommitUnverified, "commit %s has no signature GitHub verified, so its author could be forged", commit.SHA)
		case commit.CommitterID != authorID && commit.CommitterLogin != webFlowLogin:
			return refuse(CodeCommitAuthor, "commit %s is signed by neither the pull request's author nor GitHub", commit.SHA)
		}
	}
	return nil
}

func checkBranchUpdates(updates []github.BranchUpdate, headSHA string, authorID int64) error {
	expected := headSHA
	for _, update := range updates {
		if update.After != expected {
			return unavailable("GitHub's push history of the branch does not lead to %s yet", expected)
		}
		if update.ActorID != authorID {
			return refuse(CodePushedByOther, "%s was put on the branch by someone other than the pull request's author", update.After)
		}
		switch update.Type {
		case github.BranchCreated:
			return nil
		case github.BranchPushed, github.BranchForcePushed:
			expected = update.Before
		default:
			return refuse(CodePushedByOther, "%s reached the branch by %s, not by a push of the pull request's author", update.After, update.Type)
		}
	}
	if len(updates) == 0 {
		return unavailable("GitHub has no push history of the branch yet")
	}
	return refuse(CodeIncompleteChange, "GitHub's push history does not reach back to the branch's creation, so who pushed it is not known")
}
