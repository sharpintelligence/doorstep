package rollback_test

import (
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/rollback"
)

func TestEligible(t *testing.T) {
	t.Parallel()

	image := func(id core.DeploymentID, state core.State, sha string, digest core.Digest) core.Deployment {
		d := deployment(blog, state, sha, digest)
		d.ID = id
		d.Image = core.ImageRef{Repository: "ghcr.io/acme/blog", Tag: "x"}
		return d
	}
	promoted := func(id core.DeploymentID, sha string, content string) core.Deployment {
		d := deployment(blog, core.StateSucceeded, sha, "")
		d.ID, d.ContentVersion = id, content
		return d
	}
	clearedAt := time.Now()
	digestBlock := core.Block{Target: blog, Digest: digestA}
	commitBlock := core.Block{Target: blog, Commit: core.Commit{SHA: sha1}}
	clearedBlock := core.Block{Target: blog, Digest: digestA, ClearedAt: &clearedAt}

	cur := image(10, core.StateSucceeded, sha3, digestC)
	pcur := promoted(10, sha3, "c3")
	tests := []struct {
		name    string
		pins    bool
		images  []string
		current *core.Deployment
		to      core.Deployment
		blocks  []core.Block
		want    bool
	}{
		{name: "image older version", current: &cur, to: image(1, core.StateSucceeded, sha1, digestA), want: true},
		{name: "image current deployment", current: &cur, to: cur, want: false},
		{name: "image failed", current: &cur, to: image(1, core.StateFailed, sha1, digestA), want: false},
		{name: "image without digest", current: &cur, to: image(1, core.StateSucceeded, sha1, ""), want: false},
		{name: "image same digest other commit", current: &cur, to: image(1, core.StateSucceeded, sha1, digestC), want: false},
		{name: "image digest block", current: &cur, to: image(1, core.StateSucceeded, sha1, digestA), blocks: []core.Block{digestBlock}, want: false},
		{name: "image cleared block", current: &cur, to: image(1, core.StateSucceeded, sha1, digestA), blocks: []core.Block{clearedBlock}, want: true},
		{name: "image commit block ignored without pinning", current: &cur, to: image(1, core.StateSucceeded, sha1, digestA), blocks: []core.Block{commitBlock}, want: true},
		{name: "pinned commit-only block", pins: true, current: &cur, to: image(1, core.StateSucceeded, sha1, digestA), blocks: []core.Block{commitBlock}, want: false},
		{name: "pinned same digest other commit", pins: true, current: &cur, to: image(1, core.StateSucceeded, sha1, digestC), want: true},
		{name: "pinned same digest same commit", pins: true, current: &cur, to: image(1, core.StateSucceeded, sha3, digestC), want: false},
		{name: "promoted other content", current: &pcur, to: promoted(1, sha1, "c1"), want: true},
		{name: "promoted same content", current: &pcur, to: promoted(1, sha1, "c3"), want: false},
		{name: "promoted commit block", current: &pcur, to: promoted(1, sha1, "c1"), blocks: []core.Block{commitBlock}, want: false},
		{name: "promoted digest block does not apply", current: &pcur, to: promoted(1, sha1, "c1"), blocks: []core.Block{digestBlock}, want: true},
		{name: "image target under promoted current", current: &pcur, to: image(1, core.StateSucceeded, sha1, digestA), want: false},
		{name: "promoted target under image current", current: &cur, to: promoted(1, sha1, "c1"), want: false},
		{name: "no current deployment", to: image(1, core.StateSucceeded, sha1, digestA), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := rollback.Eligible(tt.pins, tt.images, tt.current, tt.to, tt.blocks); got != tt.want {
				t.Errorf("Eligible = %v, want %v", got, tt.want)
			}
		})
	}
}
