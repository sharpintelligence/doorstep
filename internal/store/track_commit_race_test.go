package store_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func TestTrackCommitIsStaleWhenConcurrentTracksLeaveTheOpenSetUnchanged(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		moves []byte
	}{
		{name: "head tracked again as existing", moves: []byte{'e'}},
		{name: "reopened back to the same open commit", moves: []byte{'f', 'e'}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			st := storetest.Open(t)
			head := mustTrack(t, st, newTrackedCommit("blog", shaOf('e')))
			entered := make(chan struct{})
			release := make(chan struct{})
			var checks atomic.Int32
			inFlight := func(ctx context.Context) (bool, error) {
				if checks.Add(1) > 1 {
					return false, nil
				}
				close(entered)
				<-release
				return true, ctx.Err()
			}

			var (
				wg      sync.WaitGroup
				outcome core.TrackOutcome
				err     error
			)
			wg.Go(func() {
				_, outcome, err = st.TrackCommit(t.Context(), newTrackedCommit("blog", shaOf('a')), inFlight)
			})
			<-entered
			for _, move := range tt.moves {
				mustTrack(t, st, newTrackedCommit("blog", shaOf(move)))
			}
			close(release)
			wg.Wait()

			if err != nil || outcome != core.TrackStale {
				t.Fatalf("TrackCommit of an overtaken push = %s, %v, want %s", outcome, err, core.TrackStale)
			}
			if got := mustGetTracked(t, st, head.ID); !got.Open() {
				t.Errorf("the overtaken push superseded the real head: %+v", got)
			}
			if n := queryInt(t, st, "SELECT count(*) FROM tracked_commits WHERE commit_sha = $1", shaOf('a')); n != 0 {
				t.Errorf("the overtaken push was tracked")
			}
		})
	}
}

func TestTrackCommitGivesUpWhenTheBranchKeepsChanging(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	mustTrack(t, st, newTrackedCommit("blog", shaOf('e')))
	racing := func(ctx context.Context) (bool, error) {
		_, _, err := st.TrackCommit(ctx, newTrackedCommit("blog", shaOf('e')), isHead(true))
		return true, err
	}
	_, _, err := st.TrackCommit(t.Context(), newTrackedCommit("blog", shaOf('a')), racing)
	if !errors.Is(err, store.ErrBranchKeptChanging) {
		t.Fatalf("TrackCommit error = %v, want %v", err, store.ErrBranchKeptChanging)
	}
}
