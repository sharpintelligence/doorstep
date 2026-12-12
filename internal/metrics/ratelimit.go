package metrics

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

type GitHubRateLimit struct {
	Installation int64
	Resource     string
	Limit        int
	Remaining    int
	Reset        time.Time
}

type GitHubRateLimitsFunc func() []GitHubRateLimit

type rateLimitCollector struct {
	remaining *prometheus.Desc
	limit     *prometheus.Desc
	reset     *prometheus.Desc
	read      GitHubRateLimitsFunc
}

func newRateLimitCollector(read GitHubRateLimitsFunc) *rateLimitCollector {
	labels := []string{"installation", "resource"}
	return &rateLimitCollector{
		remaining: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "github", "rate_limit_remaining"),
			"Requests left in the GitHub App installation's rate limit window, from the last response.",
			labels, nil,
		),
		limit: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "github", "rate_limit_limit"),
			"Requests the GitHub App installation may make per rate limit window, from the last response.",
			labels, nil,
		),
		reset: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "github", "rate_limit_reset_timestamp_seconds"),
			"Unix time the GitHub App installation's rate limit window resets, from the last response.",
			labels, nil,
		),
		read: read,
	}
}

func (c *rateLimitCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.remaining
	ch <- c.limit
	ch <- c.reset
}

func (c *rateLimitCollector) Collect(ch chan<- prometheus.Metric) {
	for _, l := range c.read() {
		labels := []string{strconv.FormatInt(l.Installation, 10), l.Resource}
		ch <- prometheus.MustNewConstMetric(c.remaining, prometheus.GaugeValue, float64(l.Remaining), labels...)
		ch <- prometheus.MustNewConstMetric(c.limit, prometheus.GaugeValue, float64(l.Limit), labels...)
		if !l.Reset.IsZero() {
			ch <- prometheus.MustNewConstMetric(c.reset, prometheus.GaugeValue, float64(l.Reset.Unix()), labels...)
		}
	}
}
