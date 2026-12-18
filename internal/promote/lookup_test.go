package promote

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/clocktest"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

type blockingBranches struct {
	*fakeBranches
	release chan struct{}
	calls   chan struct{}
}

func (b blockingBranches) Head(ctx context.Context, branch gitops.DeployBranch) (gitops.DeployHead, error) {
	b.calls <- struct{}{}
	select {
	case <-b.release:
	case <-ctx.Done():
		return gitops.DeployHead{}, ctx.Err()
	}
	return b.fakeBranches.Head(ctx, branch)
}

func TestPendingOutlivesTheRequest(t *testing.T) {
	t.Parallel()

	branches := blockingBranches{
		fakeBranches: &fakeBranches{heads: map[string]gitops.DeployHead{"deploy/ntfy": carrying(shaA)}},
		release:      make(chan struct{}),
		calls:        make(chan struct{}, 10),
	}
	s, err := New(Options{Apps: []App{ntfyApp()}, Branches: branches, Applications: &fakeApplications{}, Git: &fakeGit{main: shaA}, Compare: (&fakeCompare{}).compare})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := s.Pending(ctx, ntfy)
		done <- err
	}()
	<-branches.calls
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Pending() of a cancelled request = %v, want context.Canceled", err)
	}
	results := make(chan error, 3)
	for range 3 {
		go func() {
			_, err := s.Pending(t.Context(), ntfy)
			results <- err
		}()
	}
	close(branches.release)
	for range 3 {
		if err := <-results; err != nil {
			t.Errorf("Pending() sharing the fetch = %v", err)
		}
	}
	if got, err := s.Pending(t.Context(), ntfy); err != nil || got.Carries.SHA != shaA {
		t.Errorf("Pending() after the cancelled request = %+v, %v; want the fetched result", got, err)
	}
	if n := len(branches.calls); n != 0 {
		t.Errorf("deploy branch read %d more times, want one shared read", n)
	}
}

func TestLookupCacheEvictsExpiringEntriesFirst(t *testing.T) {
	t.Parallel()

	clock := clocktest.New(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	c := newLookupCache[string, int](3, time.Second, time.Minute, clock.Now, nil)
	fetches := 0
	get := func(key string, ttl time.Duration) {
		t.Helper()
		if _, err := c.get(t.Context(), key, func(context.Context) (int, time.Duration, error) {
			fetches++
			return fetches, ttl, nil
		}); err != nil {
			t.Fatalf("get %s: %v", key, err)
		}
	}
	has := func(key string) bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, ok := c.entries[key]
		return ok
	}
	get("kept-1", 0)
	get("expiring", time.Hour)
	get("kept-2", 0)
	get("new", 0)
	if has("expiring") || !has("kept-1") || !has("kept-2") || !has("new") {
		t.Error("an entry that expires was not evicted before permanent ones")
	}
	get("kept-2", 0)
	get("newest", 0)
	if has("kept-1") || !has("kept-2") {
		t.Error("the least recently used entry was not the one evicted")
	}
	if fetches != 5 {
		t.Errorf("fetched %d times, want 5", fetches)
	}
}
