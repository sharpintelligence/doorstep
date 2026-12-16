package cli

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/api"
	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/delegatedmerge"
	"github.com/sharpintelligence/doorstep/internal/intake"
	"github.com/sharpintelligence/doorstep/internal/notify"
)

func (d *serveDeps) buildDelegatedMerges(ctx context.Context) (api.DelegatedMerges, error) {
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
		Alerts:  mergeAlerter{notifier: d.notifier, apps: d.catalog.Apps, now: time.Now},
		Logger:  d.logger,
	})
}

type mergeAlerter struct {
	notifier notify.Notifier
	apps     []config.App
	now      func() time.Time
}

func (a mergeAlerter) WrongBase(ctx context.Context, merge core.MisplacedMerge, actor core.Actor) {
	covered := map[string]bool{}
	for _, app := range a.apps {
		if !app.Promoted() || !strings.EqualFold(string(app.Source.Repo), merge.Commit.Repository) || !addsSinks(covered, app.Notify) {
			continue
		}
		a.notifier.Notify(ctx, core.Notification{
			Kind:       core.NotificationMergeMisplaced,
			Target:     core.AppTarget(app.Name),
			Merge:      &merge,
			Actor:      actor.String(),
			OccurredAt: a.now(),
			Message: fmt.Sprintf("Pull request #%d was retargeted during a delegated merge. Commit %s is on %s instead of %s, where it passed no queue or gate. Undo it on %s.",
				merge.PullRequest, merge.Commit.SHA, merge.ActualBranch, merge.ExpectedBranch, merge.ActualBranch),
		})
	}
}

func repositoriesWithoutMergeAlerts(catalog config.Catalog) []string {
	alerted := map[string]bool{}
	for _, app := range catalog.Apps {
		if !app.Promoted() {
			continue
		}
		repository := strings.ToLower(string(app.Source.Repo))
		alerted[repository] = alerted[repository] || slices.ContainsFunc(app.Notify, func(name string) bool {
			target, ok := catalog.Notification(name)
			return ok && slices.Contains(target.EventNames(), string(core.NotificationMergeMisplaced))
		})
	}
	var silent []string
	for repository, ok := range alerted {
		if !ok {
			silent = append(silent, repository)
		}
	}
	slices.Sort(silent)
	return silent
}
