package store_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func TestRecordStepNoteNeedsTheLease(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreate(t, st, newDeployment("web"), 0)
	if _, _, ok, err := st.Claim(t.Context(), "w1", testLease); err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	note := store.StepNote{LeaseHolder: "w1", Message: "Argo CD: synced", Data: json.RawMessage(`{"step":"argocd"}`)}
	if err := st.RecordStepNote(t.Context(), d.ID, note); err != nil {
		t.Fatalf("RecordStepNote: %v", err)
	}
	note.LeaseHolder = "w2"
	if err := st.RecordStepNote(t.Context(), d.ID, note); !errors.Is(err, core.ErrLeaseLost) {
		t.Errorf("RecordStepNote by another worker = %v, want ErrLeaseLost", err)
	}
	mustExec(t, st, expireLease, d.ID)
	note.LeaseHolder = "w1"
	if err := st.RecordStepNote(t.Context(), d.ID, note); !errors.Is(err, core.ErrLeaseLost) {
		t.Errorf("RecordStepNote after the lease expired = %v, want ErrLeaseLost", err)
	}
	if err := st.RecordStepNote(t.Context(), d.ID, store.StepNote{Message: "no holder"}); err == nil {
		t.Error("RecordStepNote without a lease holder succeeded")
	}

	history, err := st.GetDeploymentHistory(t.Context(), d.ID)
	if err != nil {
		t.Fatalf("GetDeploymentHistory: %v", err)
	}
	var notes []core.Event
	for _, e := range history.Events {
		if e.Type == core.EventNote {
			notes = append(notes, e)
		}
	}
	if len(notes) != 1 || notes[0].Message != "Argo CD: synced" || notes[0].Actor != "doorstep" || string(notes[0].Data) != `{"step": "argocd"}` {
		t.Errorf("notes = %+v, want the one recorded under the lease", notes)
	}
}
