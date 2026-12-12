package metrics

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestRateLimitCollector(t *testing.T) {
	t.Parallel()

	reset := time.Date(2026, 12, 11, 13, 0, 0, 0, time.UTC)
	collector := newRateLimitCollector(func() []GitHubRateLimit {
		return []GitHubRateLimit{{Installation: 42, Resource: "core", Limit: 5000, Remaining: 1234, Reset: reset}}
	})
	want := `
# HELP doorstep_github_rate_limit_limit Requests the GitHub App installation may make per rate limit window, from the last response.
# TYPE doorstep_github_rate_limit_limit gauge
doorstep_github_rate_limit_limit{installation="42",resource="core"} 5000
# HELP doorstep_github_rate_limit_remaining Requests left in the GitHub App installation's rate limit window, from the last response.
# TYPE doorstep_github_rate_limit_remaining gauge
doorstep_github_rate_limit_remaining{installation="42",resource="core"} 1234
# HELP doorstep_github_rate_limit_reset_timestamp_seconds Unix time the GitHub App installation's rate limit window resets, from the last response.
# TYPE doorstep_github_rate_limit_reset_timestamp_seconds gauge
doorstep_github_rate_limit_reset_timestamp_seconds{installation="42",resource="core"} 1.796994e+09
`
	if err := testutil.CollectAndCompare(collector, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
	if got := testutil.CollectAndCount(newRateLimitCollector(func() []GitHubRateLimit {
		return []GitHubRateLimit{{Installation: 42, Resource: "core", Limit: 5000, Remaining: 5000}}
	})); got != 2 {
		t.Errorf("samples without a reset time = %d, want remaining and limit only", got)
	}
	if got := testutil.CollectAndCount(newRateLimitCollector(func() []GitHubRateLimit { return nil })); got != 0 {
		t.Errorf("samples before any response = %d, want 0", got)
	}
}
