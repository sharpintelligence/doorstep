package core_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
)

func setDigest(c string) core.Digest {
	return core.Digest("sha256:" + strings.Repeat(c, 64))
}

func imageOf(name, sha, digest, previous string) core.DeployedImage {
	i := core.DeployedImage{Repository: "ghcr.io/acme/" + name, Tag: strings.Repeat(sha, 40), Digest: setDigest(digest)}
	if previous != "" {
		i.PreviousDigest = setDigest(previous)
	}
	return i
}

func TestImageSetDigest(t *testing.T) {
	t.Parallel()

	api, web := imageOf("api", "1", "a", ""), imageOf("web", "1", "b", "")
	set := core.ImageSet{api, web}
	if err := set.Digest().Validate(); err != nil {
		t.Fatalf("Digest() is not a digest: %v", err)
	}
	if got := (core.ImageSet{web, api}).Digest(); got != set.Digest() {
		t.Errorf("the order of the images changes the digest: %s and %s", got, set.Digest())
	}
	rebuilt := imageOf("api", "2", "a", "c")
	if got := (core.ImageSet{rebuilt, web}).Digest(); got != set.Digest() {
		t.Errorf("the tag or the replaced digest changes the digest of the set")
	}
	swapped := core.ImageSet{imageOf("api", "1", "b", ""), imageOf("web", "1", "a", "")}
	if swapped.Digest() == set.Digest() {
		t.Errorf("two images with each other's digests have the digest of the set")
	}
	if got := set.PreviousDigest(); got != "" {
		t.Errorf("PreviousDigest() = %s without previous digests, want none", got)
	}
	if got := (core.ImageSet{}).Digest(); got != "" {
		t.Errorf("Digest() of no images = %s, want none", got)
	}
	replaced := core.ImageSet{imageOf("api", "2", "c", "a"), imageOf("web", "2", "d", "b")}
	if got := replaced.PreviousDigest(); got != set.Digest() {
		t.Errorf("PreviousDigest() = %s, want the digest of the replaced set %s", got, set.Digest())
	}
}

func TestImageSetValidate(t *testing.T) {
	t.Parallel()

	api, web := imageOf("api", "1", "a", ""), imageOf("web", "1", "b", "")
	tests := []struct {
		name string
		set  core.ImageSet
		want string
	}{
		{name: "none"},
		{name: "two", set: core.ImageSet{api, web}},
		{name: "one", set: core.ImageSet{api}, want: "2 to 10 images"},
		{name: "twice", set: core.ImageSet{api, api}, want: "listed twice"},
		{name: "no digest", set: core.ImageSet{api, {Repository: "ghcr.io/acme/web", Tag: web.Tag}}, want: "invalid image digest"},
		{name: "no tag", set: core.ImageSet{api, {Repository: "ghcr.io/acme/web", Digest: web.Digest}}, want: "tag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.set.Validate()
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("Validate() = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestDeployedDigests(t *testing.T) {
	t.Parallel()

	single := core.Deployment{Image: core.ImageRef{Repository: "ghcr.io/acme/blog", Tag: strings.Repeat("1", 40)}, Digest: setDigest("a"), PreviousDigest: setDigest("b")}
	unchanged := single
	unchanged.PreviousDigest = single.Digest
	set := core.ImageSet{imageOf("api", "1", "a", "a"), imageOf("web", "2", "c", "b")}
	several := core.Deployment{Image: core.ImageRef{Repository: "ghcr.io/acme/api", Tag: strings.Repeat("2", 40)}, Digest: set.Digest(), Images: set}
	same := core.ImageSet{imageOf("api", "1", "a", "a"), imageOf("web", "2", "c", "c")}
	tests := []struct {
		name                    string
		d                       core.Deployment
		digests, news, replaced []core.Digest
	}{
		{name: "one image", d: single, digests: []core.Digest{setDigest("a")}, news: []core.Digest{setDigest("a")}, replaced: []core.Digest{setDigest("b")}},
		{name: "one image already pinned", d: unchanged, digests: []core.Digest{setDigest("a")}, news: []core.Digest{setDigest("a")}},
		{name: "one of two images changed", d: several, digests: []core.Digest{set.Digest(), setDigest("a"), setDigest("c")}, news: []core.Digest{setDigest("c")}, replaced: []core.Digest{setDigest("b")}},
		{name: "no image changed", d: core.Deployment{Image: several.Image, Digest: same.Digest(), Images: same}, digests: []core.Digest{same.Digest(), setDigest("a"), setDigest("c")}, news: []core.Digest{setDigest("a"), setDigest("c")}},
		{name: "promoted", d: core.Deployment{ContentVersion: strings.Repeat("a", 64)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.d.Digests(); !slices.Equal(got, tt.digests) {
				t.Errorf("Digests() = %v, want %v", got, tt.digests)
			}
			if got := tt.d.NewDigests(); !slices.Equal(got, tt.news) {
				t.Errorf("NewDigests() = %v, want %v", got, tt.news)
			}
			if got := tt.d.ReplacedDigests(); !slices.Equal(got, tt.replaced) {
				t.Errorf("ReplacedDigests() = %v, want %v", got, tt.replaced)
			}
		})
	}
}
