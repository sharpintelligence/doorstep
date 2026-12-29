package api

import (
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
)

func TestDeploymentWithSeveralImages(t *testing.T) {
	t.Parallel()

	sha := strings.Repeat("1", 40)
	set := core.ImageSet{
		{Repository: "ghcr.io/acme/api", Tag: sha, Digest: core.Digest("sha256:" + strings.Repeat("a", 64))},
		{Repository: "ghcr.io/acme/web", Tag: sha, Digest: core.Digest("sha256:" + strings.Repeat("b", 64))},
	}
	got := newDeployment(core.Deployment{Image: core.ImageRef{Repository: "ghcr.io/acme/api", Tag: sha}, Digest: set.Digest(), Images: set})
	if got.Image != (image{Digest: set.Digest()}) {
		t.Errorf("image = %+v, want only the digest of the set: no repository holds it", got.Image)
	}
	if len(got.Images) != 2 || got.Images[1] != set[1] {
		t.Errorf("images = %+v, want %+v", got.Images, set)
	}
}
