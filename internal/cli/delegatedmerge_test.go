package cli

import (
	"slices"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/config"
	"github.com/sharpintelligence/doorstep/internal/core"
)

func promotedWith(name, repository string, notify ...string) config.App {
	return config.App{Name: name, Source: config.Source{Repo: config.RepoName(repository)}, Promote: &config.Promote{}, Notify: notify}
}

func TestMergeAlerterReachesEveryTargetOfTheRepositoryOnce(t *testing.T) {
	t.Parallel()

	notifier := &recordingNotifier{}
	alerter := mergeAlerter{notifier: notifier, now: time.Now, apps: []config.App{
		promotedWith("ntfy", "Example-User/homelab", "ops"),
		promotedWith("grafana", "example-user/homelab", "ops"),
		promotedWith("traefik", "example-user/homelab", "ops", "phone"),
		promotedWith("elsewhere", "example-user/other", "hooks"),
		{Name: "blog", Source: config.Source{Repo: "example-user/homelab"}, Notify: []string{"hooks"}},
	}}
	merge := core.MisplacedMerge{PullRequest: 7, Commit: core.Commit{Repository: "example-user/homelab", SHA: "abc"}, ExpectedBranch: "main", ActualBranch: "deploy/ntfy"}
	alerter.WrongBase(t.Context(), merge, core.Actor{Kind: core.ActorToken, ID: "reviewer"})

	var apps []string
	for _, n := range notifier.sent {
		apps = append(apps, n.Target.App)
		if err := n.Validate(); err != nil || *n.Merge != merge || n.Actor != "token:reviewer" || n.OccurredAt.IsZero() {
			t.Errorf("notification = %+v, %v", n, err)
		}
	}
	if want := []string{"ntfy", "traefik"}; !slices.Equal(apps, want) {
		t.Errorf("notified %v, want %v", apps, want)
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
