package github

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	secondaryLimitPause = time.Minute
	defaultRateResource = "core"
)

type RateLimit struct {
	Installation int64
	Resource     string
	Limit        int
	Remaining    int
	Reset        time.Time
}

type rateLimitKey struct {
	installationID int64
	resource       string
}

type rateHold struct {
	until time.Time
	cause APIError
}

type rateLimits struct {
	mu    sync.Mutex
	seen  map[rateLimitKey]RateLimit
	holds map[int64]rateHold
}

func (a *App) RateLimits() []RateLimit {
	a.limits.mu.Lock()
	out := make([]RateLimit, 0, len(a.limits.seen))
	for _, limit := range a.limits.seen {
		out = append(out, limit)
	}
	a.limits.mu.Unlock()
	slices.SortFunc(out, func(x, y RateLimit) int {
		return cmp.Or(cmp.Compare(x.Installation, y.Installation), strings.Compare(x.Resource, y.Resource))
	})
	return out
}

func (r *rateLimits) held(id int64, now time.Time) error {
	r.mu.Lock()
	hold, ok := r.holds[id]
	if ok && !now.Before(hold.until) {
		delete(r.holds, id)
		ok = false
	}
	r.mu.Unlock()
	if !ok {
		return nil
	}
	cause := hold.cause
	cause.RetryAfter = max(hold.until.Sub(now).Round(time.Second), time.Second)
	return fmt.Errorf("%w: requests to installation %d wait until %s: %w", ErrRateLimited, id, hold.until.Format(time.RFC3339), &cause)
}

func (r *rateLimits) record(id int64, h http.Header) {
	remaining, err := strconv.Atoi(strings.TrimSpace(h.Get("X-RateLimit-Remaining")))
	if err != nil {
		return
	}
	limit, _ := strconv.Atoi(strings.TrimSpace(h.Get("X-RateLimit-Limit")))
	resource := cmp.Or(strings.TrimSpace(h.Get("X-RateLimit-Resource")), defaultRateResource)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[rateLimitKey]RateLimit{}
	}
	r.seen[rateLimitKey{installationID: id, resource: resource}] = RateLimit{
		Installation: id,
		Resource:     resource,
		Limit:        limit,
		Remaining:    remaining,
		Reset:        parseUnixTime(h.Get("X-RateLimit-Reset")),
	}
}

func (r *rateLimits) hold(id int64, until time.Time, cause APIError, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.holds == nil {
		r.holds = map[int64]rateHold{}
	}
	current, ok := r.holds[id]
	active := ok && now.Before(current.until)
	if active && !until.After(current.until) {
		return false
	}
	r.holds[id] = rateHold{until: until, cause: cause}
	return !active
}

func holdUntil(e *APIError, now time.Time) time.Time {
	switch {
	case e.RetryAfter > 0:
		return now.Add(e.RetryAfter)
	case e.RateLimitExhausted && e.RateLimitReset.After(now):
		return e.RateLimitReset
	default:
		return now.Add(secondaryLimitPause)
	}
}

func (a *App) observeRateLimit(ctx context.Context, id int64, resp *http.Response) {
	a.limits.record(id, resp.Header)
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	resp.Body = joinedBody{Reader: io.MultiReader(bytes.NewReader(body), resp.Body), Closer: resp.Body}
	apiErr := newAPIError(resp, bytes.NewReader(body))
	if !apiErr.RateLimited() {
		return
	}
	now := a.now()
	until := holdUntil(apiErr, now)
	if a.limits.hold(id, until, *apiErr, now) {
		a.logger.WarnContext(ctx, "github rate limit reached; holding requests to the installation until it resets",
			slog.Int64("installation_id", id),
			slog.Time("until", until),
			slog.String("error", apiErr.Error()),
		)
	}
}
