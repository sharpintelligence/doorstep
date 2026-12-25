package cli

import (
	"testing"

	"github.com/sharpintelligence/doorstep/internal/config"
)

func TestPromotedAppsMarkImagesWhosePinsAnotherAppWrites(t *testing.T) {
	t.Parallel()

	app := func(name, pinDir string) config.App {
		return config.App{
			Name:   name,
			Source: config.Source{Repo: "example-user/homelab"},
			Promote: &config.Promote{
				Paths: []string{"kubernetes/apps/" + name, "kubernetes/shared"},
				Images: []config.PromoteImage{{
					Repository: "registry.example.com/private/runner",
					Paths:      []string{"images/runner"},
					Pin:        config.PromotePin{Path: pinDir},
				}},
			},
		}
	}
	catalog := config.File{Apps: []config.App{
		app("pool-a", "kubernetes/shared"),
		app("pool-b", "kubernetes/shared"),
		app("solo", "kubernetes/apps/solo"),
	}}.Catalog()
	shared := map[string]bool{}
	for _, a := range promotedApps(catalog) {
		shared[a.Target.App] = a.Images[0].Shared
	}
	if !shared["pool-a"] || !shared["pool-b"] {
		t.Errorf("Shared = %v, want both pools sharing the pin in kubernetes/shared", shared)
	}
	if shared["solo"] {
		t.Error("an app that pins the same repository in its own directory is marked shared")
	}
}
