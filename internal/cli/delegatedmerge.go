package cli

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/delegatedmerge"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

func (d *serveDeps) buildDelegatedMerges(ctx context.Context) (*delegatedmerge.Service, error) {
	if d.catalog.DelegatedMerge == nil || d.githubApp == nil {
		return nil, nil
	}
	for _, repository := range repositoriesWithoutMergeAlerts(d.catalog) {
		d.logger.WarnContext(ctx, "delegated merges have no notification target for merge.misplaced; a merge into the wrong branch would only be logged and audited",
			slog.String("repository", repository))
	}
	return delegatedmerge.New(delegatedmerge.Options{
		Catalog: d.catalog,
		GitHub:  d.githubApp,
		Checks:  intake.LiveChecks{Source: intake.GitHub{Clients: d.githubApp}},
		Audit:   d.store,
		Tokens:  d.store,
		Alerts:  mergeAlerter{notifier: d.notifier, catalog: d.catalog, now: time.Now},
		Logger:  d.logger,
	})
}

type targetNotifier interface {
	NotifyTargets(ctx context.Context, n core.Notification, names []string)
}

type mergeAlerter struct {
	notifier targetNotifier
	catalog  config.Catalog
	now      func() time.Time
}

type mergeAlertRoute struct {
	name    string
	targets []string
}

func delegatedRepositories(catalog config.Catalog) []config.DelegatedRepository {
	if catalog.DelegatedMerge == nil {
		return nil
	}
	return catalog.DelegatedMerge.Repositories
}

func mergeAlertRoutes(catalog config.Catalog, repository string) []mergeAlertRoute {
	var entries []mergeAlertRoute
	for _, entry := range delegatedRepositories(catalog) {
		if strings.EqualFold(string(entry.Repo), repository) {
			entries = append(entries, mergeAlertRoute{name: string(entry.Repo), targets: entry.Notify})
		}
	}
	var routes []mergeAlertRoute
	for _, app := range catalog.Apps {
		if strings.EqualFold(string(app.Source.Repo), repository) && (app.Promoted() || len(entries) > 0) {
			routes = append(routes, mergeAlertRoute{name: app.Name, targets: app.Notify})
		}
	}
	return append(routes, entries...)
}

func (a mergeAlerter) MergeMisplaced(ctx context.Context, merge core.MisplacedMerge, actor core.Actor) {
	covered := map[string]bool{}
	for _, route := range mergeAlertRoutes(a.catalog, merge.Commit.Repository) {
		var targets []string
		for _, name := range route.targets {
			if !covered[name] {
				covered[name] = true
				targets = append(targets, name)
			}
		}
		if len(targets) == 0 {
			continue
		}
		a.notifier.NotifyTargets(ctx, core.Notification{
			Kind:       core.NotificationMergeMisplaced,
			Target:     core.AppTarget(route.name),
			Merge:      &merge,
			Actor:      actor.String(),
			OccurredAt: a.now(),
			Message:    misplacedMessage(merge),
		}, targets)
	}
}

func misplacedMessage(merge core.MisplacedMerge) string {
	if merge.ActualBranch == "" {
		return fmt.Sprintf("doorstep asked GitHub to merge pull request #%d into %s and has not been able to confirm the result. Check whether it was merged, and into which branch.",
			merge.PullRequest, merge.ExpectedBranch)
	}
	if merge.ActualBase != "" {
		return fmt.Sprintf("Pull request #%d was merged into %s as %s, but onto %s and not onto %s, which it was reviewed against. Look at the commits %s gained in between; nobody has reviewed the update together with them.",
			merge.PullRequest, merge.ActualBranch, merge.Commit.SHA, merge.ActualBase, merge.ExpectedBase, merge.ActualBranch)
	}
	return fmt.Sprintf("Pull request #%d was retargeted during a delegated merge. Commit %s is on %s instead of %s, where it passed no queue or gate. Undo it on %s.",
		merge.PullRequest, merge.Commit.SHA, merge.ActualBranch, merge.ExpectedBranch, merge.ActualBranch)
}

func repositoriesWithoutMergeAlerts(catalog config.Catalog) []string {
	var repositories []string
	for _, app := range catalog.Apps {
		if app.Promoted() {
			repositories = append(repositories, strings.ToLower(string(app.Source.Repo)))
		}
	}
	for _, entry := range delegatedRepositories(catalog) {
		repositories = append(repositories, strings.ToLower(string(entry.Repo)))
	}
	slices.Sort(repositories)
	return slices.DeleteFunc(slices.Compact(repositories), func(repository string) bool {
		return slices.ContainsFunc(mergeAlertRoutes(catalog, repository), func(route mergeAlertRoute) bool {
			return slices.ContainsFunc(route.targets, func(name string) bool {
				target, ok := catalog.Notification(name)
				return ok && slices.Contains(target.EventNames(), string(core.NotificationMergeMisplaced))
			})
		})
	})
}
