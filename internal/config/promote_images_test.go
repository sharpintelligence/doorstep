package config

import (
	"strings"
	"testing"
	"time"
)

func withImage(mutate func(*PromoteImage)) func(*App) {
	return func(a *App) {
		img := PromoteImage{
			Repository: "registry.example.com/private/ntfy",
			Paths:      []string{"images/ntfy"},
			Pin:        PromotePin{Path: "kubernetes/apps/ntfy"},
		}
		if mutate != nil {
			mutate(&img)
		}
		a.Promote.Images = append(a.Promote.Images, img)
	}
}

func TestCatalogValidatePromotedImages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		catalog Catalog
		wantErr []string
	}{
		{name: "valid", catalog: promotedCatalog(withImage(nil))},
		{
			name: "yaml pin",
			catalog: promotedCatalog(withImage(func(i *PromoteImage) {
				i.Pin.YAML = &YAMLPin{File: "deployment.yaml", Path: "spec.template.spec.containers.0.image", Format: PinFormatReference}
			})),
		},
		{
			name:    "repository required",
			catalog: promotedCatalog(withImage(func(i *PromoteImage) { i.Repository = "" })),
			wantErr: []string{"apps[0] (ntfy): promote.images[0]: repository:"},
		},
		{
			name:    "paths required",
			catalog: promotedCatalog(withImage(func(i *PromoteImage) { i.Paths = nil })),
			wantErr: []string{"promote.images[0]: paths: is required"},
		},
		{
			name:    "paths cover the pin",
			catalog: promotedCatalog(withImage(func(i *PromoteImage) { i.Paths = []string{"kubernetes/apps"} })),
			wantErr: []string{"promote.images[0]: paths[0]: covers the pin file kubernetes/apps/ntfy/kustomization.yaml"},
		},
		{
			name:    "workflows",
			catalog: promotedCatalog(withImage(func(i *PromoteImage) { i.Paths = []string{".github/workflows"} })),
			wantErr: []string{"promote.images[0]: paths[0]:", "must not include .github/workflows"},
		},
		{
			name:    "pin outside promote.paths",
			catalog: promotedCatalog(withImage(func(i *PromoteImage) { i.Pin.Path = "kubernetes/apps/other" })),
			wantErr: []string{"promote.images[0]: pin: writes kubernetes/apps/other/kustomization.yaml, outside promote.paths"},
		},
		{
			name: "two pin strategies",
			catalog: promotedCatalog(withImage(func(i *PromoteImage) {
				i.Pin.Kustomize = &KustomizePin{}
				i.Pin.YAML = &YAMLPin{File: "a.yaml", Path: "a"}
			})),
			wantErr: []string{"promote.images[0]: pin: set exactly one of kustomize or yaml"},
		},
		{
			name: "same pin twice",
			catalog: promotedCatalog(func(a *App) {
				withImage(nil)(a)
				withImage(func(i *PromoteImage) { i.Paths = []string{"images/other"} })(a)
			}),
			wantErr: []string{"promote.images[1]: pin: writes the same image pin as promote.images[0]"},
		},
		{
			name: "same pin as another promoted app",
			catalog: promotedCatalog(withImage(nil), App{
				Name:    "ntfy-copy",
				Source:  Source{Repo: "example-user/homelab"},
				Promote: &Promote{Paths: []string{"kubernetes/apps/ntfy"}},
			}),
		},
		{
			name: "resolve timeout too long",
			catalog: promotedCatalog(withImage(func(i *PromoteImage) {
				i.ResolveTimeout = new(Duration(7 * time.Hour))
			})),
			wantErr: []string{"promote.images[0]: resolve_timeout: must be positive and at most 6h0m0s"},
		},
		{
			name: "staging",
			catalog: promotedCatalog(func(a *App) {
				withImage(nil)(a)
				a.Staging = Staging{Enabled: true, Path: "kubernetes/staging/ntfy"}
			}),
			wantErr: []string{"staging.enabled: not supported for a promoted app with promote.images"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.catalog.Validate()
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil, want %q", tt.wantErr)
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("Validate() = %v, want it to contain %q", err, want)
				}
			}
		})
	}
}

func TestCatalogValidatePromotedImageSharedByTwoApps(t *testing.T) {
	t.Parallel()

	other := promotedApp()
	other.Name = "ntfy-copy"
	withImage(nil)(&other)
	err := promotedCatalog(withImage(nil), other).Validate()
	if err == nil || !strings.Contains(err.Error(), "apps[1] (ntfy-copy): promote.images[0].pin: writes the same image pin as apps[0] (ntfy)") {
		t.Fatalf("Validate() = %v, want the shared pin refused", err)
	}
}

func TestPromotedImageDefaults(t *testing.T) {
	t.Parallel()

	app := promotedCatalog(withImage(func(i *PromoteImage) {
		i.Paths = []string{"images/ntfy/", "kubernetes/apps/ntfy"}
		i.Pin.Path = "kubernetes/apps/ntfy/"
	})).Apps[0]
	img := app.Promote.Images[0]
	if img.Pin.Kustomize == nil || img.Pin.Kustomize.Image != img.Repository {
		t.Errorf("Pin = %+v, want a kustomize pin named %s", img.Pin, img.Repository)
	}
	if got := img.ResolveTimeoutOrDefault(); got != DefaultImageResolveTimeout {
		t.Errorf("ResolveTimeout = %s, want %s", got, DefaultImageResolveTimeout)
	}
	if got, want := strings.Join(app.Promote.VersionPaths(), ","), "kubernetes/apps/ntfy,kubernetes/app-baseline,images/ntfy"; got != want {
		t.Errorf("VersionPaths() = %s, want %s", got, want)
	}
	if file, _ := img.Pin.File(); file != "kubernetes/apps/ntfy/kustomization.yaml" {
		t.Errorf("Pin.File() = %s", file)
	}
}
