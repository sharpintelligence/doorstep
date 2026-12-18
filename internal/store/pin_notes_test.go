package store_test

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func TestPinPullRequest(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreateIn(t, st, newDeployment("web"), core.StatePinning)
	other := mustCreateIn(t, st, newDeployment("api"), core.StatePinning)
	if got, err := st.PinPullRequest(t.Context(), d.ID); err != nil || got != 0 {
		t.Errorf("PinPullRequest before a merge = %d, %v, want 0", got, err)
	}
	for _, number := range []int{7, 9} {
		mustExec(t, st, `INSERT INTO deployment_events (deployment_id, app_id, type, actor, message, data)
SELECT id, app_id, 'note', 'doorstep', 'merging', $2::jsonb FROM deployments WHERE id = $1`, d.ID, fmt.Sprintf(`{"step":"pin_merge","pull_request":%d}`, number))
		if got, err := st.PinPullRequest(t.Context(), d.ID); err != nil || got != number {
			t.Errorf("PinPullRequest = %d, %v, want %d", got, err, number)
		}
	}
	if got, err := st.PinPullRequest(t.Context(), other.ID); err != nil || got != 0 {
		t.Errorf("PinPullRequest of another deployment = %d, %v, want 0", got, err)
	}
}

func TestRecordStrayPin(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreateIn(t, st, newDeployment("web"), core.StatePinning)
	other := mustCreateIn(t, st, newDeployment("api"), core.StatePinning)
	const callers = 8
	var first atomic.Int32
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			recorded, err := st.RecordStrayPin(t.Context(), d.ID, "check it")
			if err != nil {
				t.Errorf("RecordStrayPin: %v", err)
			}
			if recorded {
				first.Add(1)
			}
		})
	}
	wg.Wait()
	if got := first.Load(); got != 1 {
		t.Errorf("recorded %d times, want once", got)
	}
	if recorded, err := st.RecordStrayPin(t.Context(), other.ID, "check it"); err != nil || !recorded {
		t.Errorf("RecordStrayPin of another deployment = %t, %v, want recorded", recorded, err)
	}
}
