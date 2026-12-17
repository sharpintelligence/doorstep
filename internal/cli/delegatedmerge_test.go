package cli

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
)

type recordingTargets struct {
	sent    []core.Notification
	targets map[string][]string
}

func (r *recordingTargets) NotifyTargets(_ context.Context, n core.Notification, names []string) {
	if r.targets == nil {
		r.targets = map[string][]string{}
	}
	r.sent = append(r.sent, n)
	r.targets[n.Target.App] = names
}

func promotedWith(name, repository string, notify ...string) config.App {
	return config.App{Name: name, Source: config.Source{Repo: config.RepoName(repository)}, Promote: &config.Promote{}, Notify: notify}
}

func TestMergeAlerterReachesEveryTargetOfTheRepositoryOnce(t *testing.T) {
	t.Parallel()

	notifier := &recordingTargets{}
	alerter := mergeAlerter{notifier: notifier, now: time.Now, apps: []config.App{
		promotedWith("ntfy", "Example-User/homelab", "ops"),
		promotedWith("grafana", "example-user/homelab", "ops"),
		promotedWith("traefik", "example-user/homelab", "ops", "phone"),
		promotedWith("elsewhere", "example-user/other", "hooks"),
		{Name: "blog", Source: config.Source{Repo: "example-user/homelab"}, Notify: []string{"hooks"}},
	}}
	merge := core.MisplacedMerge{PullRequest: 7, Commit: core.Commit{Repository: "example-user/homelab", SHA: "abc"}, ExpectedBranch: "main", ActualBranch: "deploy/ntfy"}
	alerter.MergeMisplaced(t.Context(), merge, core.Actor{Kind: core.ActorToken, ID: "reviewer"})

	want := map[string][]string{"ntfy": {"ops"}, "traefik": {"phone"}}
	if !maps.EqualFunc(notifier.targets, want, slices.Equal) {
		t.Errorf("notified %v, want %v", notifier.targets, want)
	}
	for _, n := range notifier.sent {
		if err := n.Validate(); err != nil || *n.Merge != merge || n.Actor != "token:reviewer" || n.OccurredAt.IsZero() {
			t.Errorf("notification = %+v, %v", n, err)
		}
	}
}

func TestMisplacedMessageSaysWhenTheBranchIsNotKnown(t *testing.T) {
	t.Parallel()

	message := misplacedMessage(core.MisplacedMerge{PullRequest: 7, ExpectedBranch: "main"})
	if !strings.Contains(message, "has not been able to confirm") || strings.Contains(message, "Undo") {
		t.Errorf("message = %q", message)
	}
}

func TestMisplacedMessageSaysWhatTheBaseGained(t *testing.T) {
	t.Parallel()

	message := misplacedMessage(core.MisplacedMerge{
		PullRequest: 7, Commit: core.Commit{SHA: "merged"}, ExpectedBranch: "main", ActualBranch: "main", ExpectedBase: "reviewed", ActualBase: "late",
	})
	for _, part := range []string{"merged", "main", "reviewed", "late"} {
		if !strings.Contains(message, part) {
			t.Errorf("message = %q, want %s in it", message, part)
		}
	}
	if strings.Contains(message, "Undo") || strings.Contains(message, "retargeted") {
		t.Errorf("message = %q, want no request to undo it", message)
	}
}

func TestRepositoriesWithoutMergeAlerts(t *testing.T) {
	t.Parallel()

	catalog := config.Catalog{
		Notifications: []config.Notification{{Name: "ops"}, {Name: "failures", Events: []string{"deploy.failed"}}},
		Apps: []config.App{
			promotedWith("a", "example-user/covered", "failures"), promotedWith("b", "example-user/covered", "ops"),
			promotedWith("c", "example-user/filtered", "failures"), promotedWith("d", "example-user/silent"),
			{Name: "image", Source: config.Source{Repo: "example-user/image"}},
		},
	}
	if got, want := repositoriesWithoutMergeAlerts(catalog), []string{"example-user/filtered", "example-user/silent"}; !slices.Equal(got, want) {
		t.Errorf("repositories = %v, want %v", got, want)
	}
}
