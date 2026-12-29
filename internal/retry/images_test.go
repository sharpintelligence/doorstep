package retry_test

import (
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/retry"
)

func TestClassifyLooksAtTheImagesThatChanged(t *testing.T) {
	t.Parallel()

	set := func(d *core.Deployment) {
		d.Images = core.ImageSet{
			{Repository: "ghcr.io/acme/api", Tag: pinCommit, Digest: digestOther, PreviousDigest: digestOther},
			{Repository: "ghcr.io/acme/web", Tag: pinCommit, Digest: digestNew, PreviousDigest: digestOld},
		}
		d.Digest = d.Images.Digest()
	}
	f := stayedDegraded("web is degraded", set)
	tests := []struct {
		name string
		pods []core.PodStatus
		want core.FailureClass
	}{
		{name: "the changed image crashes", pods: []core.PodStatus{pod("web", "pi-1", digestNew, crashing(1)), pod("api", "pi-2", digestOther, ready)}, want: core.FailureVersion},
		{name: "the replaced image crashes there too", pods: []core.PodStatus{pod("web", "pi-1", digestNew, crashing(1)), pod("web-old", "pi-1", digestOld, crashing(1))}, want: core.FailureTransient},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := retry.Classify(retry.Input{Failure: f, Pods: tt.pods, PodsInspected: true})
			if got.Verdict != tt.want || got.Digest != f.Deployment.Digest {
				t.Errorf("Classify() = %+v, want %s for %s", got, tt.want, f.Deployment.Digest)
			}
		})
	}
}
