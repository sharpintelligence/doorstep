package store_test

import (
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func mergeEntry(action core.AuditAction, detail string) core.AuditEntry {
	return core.AuditEntry{Actor: core.Actor{Kind: core.ActorToken, ID: "reviewer"}, Role: core.RoleViewer, Action: action, Detail: json.RawMessage(detail)}
}

func TestRecordAuditOnce(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	const writers = 8
	var recorded atomic.Int32
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			first, err := st.RecordAuditOnce(t.Context(), mergeEntry(core.AuditMergeAlert, `{"merge_commit_sha":"a","pull_request":7}`), json.RawMessage(`{"merge_commit_sha":"a"}`))
			if err != nil {
				t.Errorf("RecordAuditOnce: %v", err)
			}
			if first {
				recorded.Add(1)
			}
		})
	}
	wg.Wait()
	if got := recorded.Load(); got != 1 {
		t.Errorf("recorded %d times, want once", got)
	}
	for _, other := range []core.AuditEntry{mergeEntry(core.AuditMergeAlert, `{"merge_commit_sha":"b"}`), mergeEntry(core.AuditMergeResult, `{"merge_commit_sha":"a"}`)} {
		if first, err := st.RecordAuditOnce(t.Context(), other, other.Detail); err != nil || !first {
			t.Errorf("RecordAuditOnce(%s %s) = %t, %v, want recorded", other.Action, other.Detail, first, err)
		}
	}
}

func TestPendingMerges(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	record := func(action core.AuditAction, attempt, outcome string) {
		if err := st.RecordAudit(t.Context(), mergeEntry(action, fmt.Sprintf(`{"attempt":%q,"outcome":%q}`, attempt, outcome))); err != nil {
			t.Fatalf("RecordAudit: %v", err)
		}
	}
	record(core.AuditMergeRequest, "settled", "accepted")
	record(core.AuditMergeResult, "settled", "merged")
	record(core.AuditMergeRequest, "unverified", "accepted")
	record(core.AuditMergeResult, "unverified", "merged_unverified")
	record(core.AuditMergeRequest, "crashed", "accepted")
	record(core.AuditMergeRequest, "refused", "refused")

	filter := core.PendingMergeFilter{MaxAge: time.Hour, FinalOutcomes: []string{"merged", "not_merged"}, Limit: 10}
	pending, err := st.PendingMerges(t.Context(), filter)
	if err != nil {
		t.Fatalf("PendingMerges: %v", err)
	}
	var attempts []string
	for _, entry := range pending {
		var d struct {
			Attempt string `json:"attempt"`
		}
		if err := json.Unmarshal(entry.Detail, &d); err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, d.Attempt)
	}
	if fmt.Sprint(attempts) != "[crashed unverified]" || pending[0].Actor.ID != "reviewer" || pending[0].Role != core.RoleViewer {
		t.Errorf("pending = %v (%+v), want crashed and unverified", attempts, pending)
	}
	filter.MinAge = time.Minute
	if recent, err := st.PendingMerges(t.Context(), filter); err != nil || len(recent) != 0 {
		t.Errorf("pending older than a minute = %+v, %v, want none", recent, err)
	}
}
