package engine_test

import (
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
)

func TestHandleSyncRecordsEachArgoCDChange(t *testing.T) {
	t.Parallel()

	finished := time.Date(2026, 12, 9, 5, 0, 40, 0, time.UTC)
	reconciled := finished.Add(5 * time.Second)
	unreachable := core.SyncStatus{
		State:               core.SyncSynced,
		Revision:            argoSHA,
		Revisions:           []string{argoSHA},
		Health:              core.Health{Status: core.HealthHealthy},
		OperationPhase:      core.OperationSucceeded,
		OperationFinishedAt: finished,
		ReconciledAt:        reconciled,
		Failure:             &core.SyncFailure{Reason: core.SyncReasonRepoUnreachable, Message: "doorstep cannot reach GitHub"},
	}
	ready := syncedStatus()
	ready.Revisions = []string{argoSHA}
	ready.ReconciledAt = reconciled.Add(time.Minute)

	h := newHarness()
	h.sync.seen = []core.SyncStatus{unreachable, unreachable, ready}
	d := h.store.add(in(core.StateSyncing, deploy()))
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	notes := h.store.recordedNotes()
	wantMessages := []string{
		"Argo CD: synced at 1111111 (pin not reached), healthy; sync Succeeded at 2026-12-09T05:00:40Z; reconciled at 2026-12-09T05:00:45Z; waiting: repository_unreachable: doorstep cannot reach GitHub",
		"Argo CD: synced at 1111111 (pin reached), healthy; reconciled at 2026-12-09T05:01:45Z",
	}
	if len(notes) != len(wantMessages) {
		t.Fatalf("notes = %+v, want %d", notes, len(wantMessages))
	}
	for i, want := range wantMessages {
		if notes[i].message != want || notes[i].id != d.ID || notes[i].holder != worker {
			t.Errorf("note %d = %+v, want message %q", i, notes[i], want)
		}
	}
	first := notes[0].data
	wantData := map[string]any{
		"step":                  string(core.NoteArgoCD),
		"pin":                   pinSHA,
		"sync":                  string(core.SyncSynced),
		"revision":              argoSHA,
		"reached":               false,
		"health":                string(core.HealthHealthy),
		"operation_phase":       core.OperationSucceeded,
		"operation_finished_at": "2026-12-09T05:00:40Z",
		"reconciled_at":         "2026-12-09T05:00:45Z",
		"waiting":               string(core.SyncReasonRepoUnreachable),
		"detail":                "doorstep cannot reach GitHub",
	}
	if len(first) != len(wantData) {
		t.Errorf("note data = %v, want %v", first, wantData)
	}
	for key, want := range wantData {
		if first[key] != want {
			t.Errorf("note data %s = %v, want %v", key, first[key], want)
		}
	}
	if got := h.store.states(); len(got) == 0 || got[0] != core.StateVerifying {
		t.Errorf("transitions = %v, want verifying first", got)
	}
}

func TestHandleSyncCapsArgoCDNotes(t *testing.T) {
	t.Parallel()

	progressing := core.SyncStatus{State: core.SyncSynced, Revision: pinSHA, Health: core.Health{Status: core.HealthProgressing}}
	healthy := core.SyncStatus{State: core.SyncSynced, Revision: pinSHA, Health: core.Health{Status: core.HealthHealthy}}
	var seen []core.SyncStatus
	for range engine.MaxArgoCDNotes + 5 {
		seen = append(seen, progressing, healthy)
	}

	h := newHarness()
	h.sync.seen = seen
	d := h.store.add(in(core.StateSyncing, deploy()))
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	notes := h.store.recordedNotes()
	if len(notes) != engine.MaxArgoCDNotes+1 {
		t.Fatalf("recorded %d notes, want %d", len(notes), engine.MaxArgoCDNotes+1)
	}
	last := notes[len(notes)-1]
	if last.message != "Argo CD changed again; later changes in this wait are not recorded" || last.data["truncated"] != true {
		t.Errorf("last note = %+v, want the truncation note", last)
	}
}

func TestHandleSyncRecordsNoNotesWithoutTheLease(t *testing.T) {
	t.Parallel()

	h := newHarness()
	h.sync.seen = []core.SyncStatus{syncedStatus()}
	d := h.store.add(in(core.StateSyncing, deploy()))
	h.store.takeOver()
	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if notes := h.store.recordedNotes(); len(notes) != 0 {
		t.Errorf("notes = %+v, want none from a worker without the lease", notes)
	}
}
