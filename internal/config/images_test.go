package config

import (
	"strings"
	"testing"
	"time"
)

const shopConfig = `
apps:
  - name: shop
    source:
      repo: example-user/shop
    images:
      - repository: ghcr.io/example-user/shop-api
      - repository: ghcr.io/example-user/shop-web
        resolve_timeout: 1h
        pin:
          kustomize:
            image: web
    gitops:
      repo: example-user/homelab
      path: apps/shop
`

func shopCatalog(mutate func(*Catalog)) Catalog {
	c := File{Apps: []App{{
		Name:   "shop",
		Source: Source{Repo: "example-user/shop"},
		Images: []AppImage{{Repository: "ghcr.io/example-user/shop-api"}, {Repository: "ghcr.io/example-user/shop-web"}},
		GitOps: GitOps{Repo: "example-user/homelab", Path: "apps/shop"},
	}}}.Catalog()
	if mutate != nil {
		mutate(&c)
	}
	return c
}

func TestAppWithSeveralImages(t *testing.T) {
	t.Parallel()

	file, err := Parse(strings.NewReader(shopConfig))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	c := file.Catalog()
	if err := c.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	app := c.Apps[0]
	images := app.ImageList()
	if len(images) != 2 || images[0].Pin.Kustomize.Image != "ghcr.io/example-user/shop-api" || images[1].Pin.Kustomize.Image != "web" {
		t.Errorf("images = %+v, want each pinned under its own name by default", images)
	}
	if images[0].ResolveTimeoutOrDefault() != DefaultImageResolveTimeout || images[1].ResolveTimeoutOrDefault() != time.Hour {
		t.Errorf("resolve timeouts = %s and %s", images[0].ResolveTimeoutOrDefault(), images[1].ResolveTimeoutOrDefault())
	}
	if app.ImageRepository() != "ghcr.io/example-user/shop-api" || app.Pin != (Pin{}) {
		t.Errorf("first image = %q, pin = %+v", app.ImageRepository(), app.Pin)
	}
	if app.Staging.Branch != ImagesStagingBranch {
		t.Errorf("staging branch = %q, want %q: a template for one image cannot render the file", app.Staging.Branch, ImagesStagingBranch)
	}
	one := validCatalog().Apps[0]
	if images := one.ImageList(); len(images) != 1 || images[0].Repository != one.Image.Repository || images[0].Pin != one.Pin {
		t.Errorf("an app with one image lists %+v", images)
	}
}

func TestCatalogValidateImages(t *testing.T) {
	t.Parallel()

	yamlPin := func(file, path string) Pin {
		return Pin{YAML: &YAMLPin{File: file, Path: path, Format: PinFormatDigest}}
	}
	other := func(mutate func(*App)) func(*Catalog) {
		return func(c *Catalog) {
			a := App{Name: "other", Source: Source{Repo: "example-user/other"}, Image: Image{Repository: "ghcr.io/example-user/other"}, GitOps: GitOps{Repo: "example-user/homelab", Path: "apps/shop"}}
			mutate(&a)
			c.Apps = append(c.Apps, a.withDefaults())
		}
	}
	tests := []struct {
		name   string
		mutate func(*Catalog)
		want   []string
	}{
		{name: "valid"},
		{name: "one values file", mutate: func(c *Catalog) {
			c.Apps[0].Images[0].Pin, c.Apps[0].Images[1].Pin = yamlPin("values.yaml", "api.digest"), yamlPin("values.yaml", "web.digest")
		}},
		{name: "image as well", mutate: func(c *Catalog) { c.Apps[0].Image.Repository = "ghcr.io/example-user/shop" }, want: []string{"apps[0] (shop): image: set either image or images"}},
		{name: "pin as well", mutate: func(c *Catalog) { c.Apps[0].Pin = yamlPin("values.yaml", "digest") }, want: []string{"apps[0] (shop): pin: not allowed with images"}},
		{name: "one", mutate: func(c *Catalog) { c.Apps[0].Images = c.Apps[0].Images[:1] }, want: []string{"images: has 1 images (want 2 to 10; use image for one)"}},
		{name: "the same repository", mutate: func(c *Catalog) { c.Apps[0].Images[1].Repository = c.Apps[0].Images[0].Repository }, want: []string{"images[1]: repository: duplicate of images[0]"}},
		{name: "bad repository", mutate: func(c *Catalog) { c.Apps[0].Images[1].Repository = "shop:latest" }, want: []string{"apps[0] (shop): images[1]: repository:"}},
		{name: "the same pin", mutate: func(c *Catalog) { c.Apps[0].Images[1].Pin.Kustomize.Image = c.Apps[0].Images[0].Repository }, want: []string{"images[1].pin: writes the same image pin as apps[0] (shop)"}},
		{name: "paths", mutate: func(c *Catalog) {
			c.Apps[0].Images[1].Paths = []string{"web", "package.json", ".github/workflows/images.yaml"}
		}},
		{name: "path patterns", mutate: func(c *Catalog) { c.Apps[0].Images[1].Paths = []string{"web/**"} }, want: []string{`images[1]: paths[0]: "web/**" must name a directory or file, not a pattern`}},
		{name: "the whole repository", mutate: func(c *Catalog) { c.Apps[0].Images[1].Paths = []string{""} }, want: []string{"images[1]: paths[0]: must name a directory or file below the repository root"}},
		{name: "a path outside", mutate: func(c *Catalog) { c.Apps[0].Images[1].Paths = []string{"../web", "web", "web"} }, want: []string{"images[1]: paths[0]:", "images[1]: paths[2]: duplicate of paths[1]"}},
		{name: "two files", mutate: func(c *Catalog) {
			c.Apps[0].Images[0].Pin, c.Apps[0].Images[1].Pin = yamlPin("api.yaml", "digest"), yamlPin("web.yaml", "digest")
		}, want: []string{"images[1]: pin: is not in the file images[0] is pinned in"}},
		{name: "kustomize and yaml", mutate: func(c *Catalog) { c.Apps[0].Images[1].Pin = yamlPin("values.yaml", "digest") }, want: []string{"images[1]: pin: is not in the file images[0] is pinned in"}},
		{name: "resolve timeout", mutate: func(c *Catalog) { c.Apps[0].Images[1].ResolveTimeout = durPtr(7 * time.Hour) }, want: []string{"images[1]: resolve_timeout: must be positive and at most 6h"}},
		{name: "source ref with yaml pins", mutate: func(c *Catalog) {
			c.Apps[0].GitOps.PinSourceRef = true
			c.Apps[0].Images[0].Pin, c.Apps[0].Images[1].Pin = yamlPin("values.yaml", "api.digest"), yamlPin("values.yaml", "web.digest")
		}, want: []string{"gitops.pin_source_ref: needs a kustomize pin"}},
		{name: "another app in the same kustomization", mutate: other(func(*App) {})},
		{name: "another app pins the second image", mutate: other(func(a *App) { a.Pin = Pin{Kustomize: &KustomizePin{Image: "ghcr.io/example-user/shop-web"}} }), want: []string{"apps[1] (other): pin: writes the same image pin as apps[0] (shop)"}},
		{name: "a promoted app", mutate: func(c *Catalog) {
			a := promotedCatalog(nil).Apps[0]
			a.Images = c.Apps[0].Images
			c.Apps = []App{a}
		}, want: []string{"images: not allowed with promote"}},
		{name: "inside a promoted app's paths", mutate: func(c *Catalog) {
			a := promotedCatalog(nil).Apps[0]
			c.Apps[0].GitOps.Repo, c.Apps[0].GitOps.Branch, c.Apps[0].GitOps.Path = a.Source.Repo, a.Source.Branch, a.Promote.Paths[0]
			c.Apps = append(c.Apps, a)
		}, want: []string{"inside the promote.paths of apps[1]"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := shopCatalog(tt.mutate).Validate()
			if len(tt.want) == 0 {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			for _, want := range tt.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("Validate() = %v, want %q", err, want)
				}
			}
		})
	}
}
