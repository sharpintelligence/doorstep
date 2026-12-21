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
	approvers  []string
	authors    []int64
	neverMerge []string
	apps       []config.App
}

func newPolicy(catalog config.Catalog) policy {
	settings := catalog.DelegatedMerge
	p := policy{
		approvers:  slices.Clone(settings.Approvers),
		authors:    settings.AuthorIDs(),
		neverMerge: settings.NeverMergePatterns(),
	}
	for _, app := range catalog.Apps {
		if app.Promoted() {
			p.apps = append(p.apps, app)
		}
	}
	return p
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

func (p policy) appsOf(repository string) []config.App {
	var apps []config.App
	for _, app := range p.apps {
		if strings.EqualFold(string(app.Source.Repo), repository) {
			apps = append(apps, app)
		}
	}
	return apps
}

func appsFollowing(apps []config.App, branch string) []config.App {
	var following []config.App
	for _, app := range apps {
		if app.Source.Branch == branch {
			following = append(following, app)
		}
	}
	return following
}

func (p policy) appsChanged(apps []config.App, files []github.ChangedFile) ([]config.App, error) {
	changed := make([]bool, len(apps))
	for _, path := range touchedPaths(files) {
		if pathglob.MatchAny(p.neverMerge, path) {
			return nil, refuse(CodePathProtected, "%q matches the paths that are never merged on an approver's word", path)
		}
		covered := false
		for i, app := range apps {
			if app.PathCovered(path) {
				covered, changed[i] = true, true
			}
		}
		if !covered {
			return nil, refuse(CodePathNotPromoted, "%q is outside the promote.paths of every promoted app", path)
		}
	}
	var out []config.App
	for i, app := range apps {
		if changed[i] {
			out = append(out, app)
		}
	}
	return out, nil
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

func requiredChecks(apps []config.App) ([]string, error) {
	var required []string
	for _, app := range apps {
		if len(app.Source.RequiredChecks) == 0 {
			return nil, refuse(CodeChecksNotConfigured, "app %s names no source.required_checks, so nothing proves the pull request was tested", app.Name)
		}
		for _, check := range app.Source.RequiredChecks {
			if !slices.Contains(required, check) {
				required = append(required, check)
			}
		}
	}
	return required, nil
}

func checkMigrationTracked(apps []config.App) error {
	for _, app := range apps {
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
