package notify

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
)

func TestNotificationsNameEveryImage(t *testing.T) {
	t.Parallel()

	n := sampleNamed(t, "deploy-succeeded")
	d := *n.Deployment
	d.Images = core.ImageSet{
		{Repository: "ghcr.io/acme/shop-api", Tag: strings.Repeat("1", 40), Digest: core.Digest("sha256:" + strings.Repeat("a", 64))},
		{Repository: "ghcr.io/acme/shop-web", Tag: strings.Repeat("1", 40), Digest: core.Digest("sha256:" + strings.Repeat("b", 64))},
	}
	d.Digest = d.Images.Digest()
	n.Deployment = &d

	message, err := json.Marshal(slackMessageFor(n, testLinks()))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{"*Images*", "shop-api sha256:aaaaaaaaaaaa", "shop-web sha256:bbbbbbbbbbbb"} {
		if !strings.Contains(string(message), want) {
			t.Errorf("Slack message lacks %q: %s", want, message)
		}
	}
	payload := webhookPayloadFor(n, "id", testLinks())
	if payload.Deployment.Image != "" || payload.Deployment.Digest != string(d.Digest) || len(payload.Deployment.Images) != 2 {
		t.Errorf("webhook deployment = %+v, want both images, the digest of the set and no single image", payload.Deployment)
	}
}
