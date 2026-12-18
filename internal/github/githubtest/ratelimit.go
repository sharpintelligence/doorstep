package githubtest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"time"
)

const DefaultRateLimit = 5000

type meter struct {
	limit       int
	used        int
	reset       time.Time
	enforced    bool
	secondary   time.Duration
	requests    int
	notModified int
}

type Usage struct {
	Requests    int
	Charged     int
	NotModified int
}

func (s *Server) LimitRate(installationID int64, limit int, reset time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.meterLocked(installationID)
	m.limit, m.reset, m.enforced, m.used = limit, reset, true, 0
}

func (s *Server) LimitSecondary(installationID int64, retryAfter time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meterLocked(installationID).secondary = retryAfter
}

func (s *Server) Usage(installationID int64) Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.meterLocked(installationID)
	return Usage{Requests: m.requests, Charged: m.used, NotModified: m.notModified}
}

func (s *Server) ResetUsage(installationID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.meterLocked(installationID)
	m.requests, m.notModified = 0, 0
	if !m.enforced {
		m.used = 0
	}
}

func (s *Server) meterLocked(installationID int64) *meter {
	if s.meters == nil {
		s.meters = map[int64]*meter{}
	}
	now := s.now()
	m, ok := s.meters[installationID]
	if !ok {
		m = &meter{limit: DefaultRateLimit, reset: now.Add(time.Hour).Truncate(time.Second)}
		s.meters[installationID] = m
	}
	if !now.Before(m.reset) {
		m.used, m.reset = 0, now.Add(time.Hour).Truncate(time.Second)
	}
	return m
}

func (m *meter) headers(h http.Header) {
	values := map[string]string{
		"X-RateLimit-Limit":     strconv.Itoa(m.limit),
		"X-RateLimit-Remaining": strconv.Itoa(max(m.limit-m.used, 0)),
		"X-RateLimit-Used":      strconv.Itoa(m.used),
		"X-RateLimit-Reset":     strconv.FormatInt(m.reset.Unix(), 10),
		"X-RateLimit-Resource":  "core",
	}
	for key, value := range values {
		if h.Get(key) == "" {
			h.Set(key, value)
		}
	}
}

func (s *Server) metered(w http.ResponseWriter, r *http.Request, installationID int64, h http.Handler) {
	s.mu.Lock()
	m := s.meterLocked(installationID)
	m.requests++
	switch {
	case m.secondary > 0:
		retry := m.secondary
		m.secondary = 0
		m.headers(w.Header())
		s.mu.Unlock()
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())))
		WriteError(w, http.StatusTooManyRequests, "You have exceeded a secondary rate limit. Please wait a few minutes before you try again.")
		return
	case m.enforced && m.used >= m.limit:
		m.headers(w.Header())
		s.mu.Unlock()
		WriteError(w, http.StatusForbidden, fmt.Sprintf("API rate limit exceeded for installation ID %d.", installationID))
		return
	}
	s.mu.Unlock()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	header := rec.Header()
	notModified := false
	if r.Method == http.MethodGet && rec.Code == http.StatusOK {
		sum := sha256.Sum256(rec.Body.Bytes())
		etag := `W/"` + hex.EncodeToString(sum[:16]) + `"`
		header.Set("ETag", etag)
		notModified = r.Header.Get("If-None-Match") == etag
	}

	s.mu.Lock()
	if notModified {
		m.notModified++
	} else {
		m.used++
	}
	m.headers(header)
	s.mu.Unlock()

	maps.Copy(w.Header(), header)
	if notModified {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(rec.Code)
	_, _ = w.Write(rec.Body.Bytes())
}
