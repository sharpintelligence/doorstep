package store_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func gateResult(id core.DeploymentID, name string, status core.GateStatus) core.GateResult {
	return core.GateResult{
		DeploymentID: id,
		Name:         name,
		Type:         "health",
		Phase:        core.GatePhaseAfter,
		Status:       status,
		Message:      name + " is " + string(status),
	}
}

func mustRecord(t *testing.T, st *store.Store, r core.GateResult) (core.GateResult, bool) {
	t.Helper()
	stored, changed, err := st.RecordGateResult(t.Context(), r, "")
	if err != nil {
		t.Fatalf("RecordGateResult(%s %s): %v", r.Name, r.Status, err)
	}
	return stored, changed
}

func countGateEvents(t *testing.T, st *store.Store, id core.DeploymentID) int {
	t.Helper()
	return queryInt(t, st, "SELECT count(*) FROM deployment_events WHERE deployment_id = $1 AND type = 'gate'", id)
}

func backdateGate(t *testing.T, st *store.Store, id core.DeploymentID, name string) {
	t.Helper()
	mustExec(t, st, "UPDATE gate_results SET started_at = started_at - interval '1 hour' WHERE deployment_id = $1 AND name = $2", id, name)
}

func TestRecordGateResultInsertsPending(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreate(t, st, newDeployment("web"), 0)

	stored, changed := mustRecord(t, st, gateResult(d.ID, "health", core.GatePending))
	if !changed {
		t.Error("first recording reported unchanged")
	}
	if stored.DeploymentID != d.ID || stored.Name != "health" || stored.Type != "health" || stored.Phase != core.GatePhaseAfter {
		t.Errorf("stored identity = %+v", stored)
	}
	if stored.Status != core.GatePending || stored.Message != "health is pending" {
		t.Errorf("stored status = %s %q", stored.Status, stored.Message)
	}
	if stored.FinishedAt != nil {
		t.Errorf("pending FinishedAt = %v, want nil", stored.FinishedAt)
	}
	if stored.StartedAt.IsZero() || stored.UpdatedAt.Before(stored.StartedAt) {
		t.Errorf("StartedAt = %v, UpdatedAt = %v", stored.StartedAt, stored.UpdatedAt)
	}
	if string(stored.Evidence) != "{}" {
		t.Errorf("default evidence = %s, want {}", stored.Evidence)
	}
	if n := countGateEvents(t, st, d.ID); n != 1 {
		t.Errorf("gate events = %d, want 1", n)
	}

	var message, data string
	if err := store.QueryRowSQL(t.Context(), st, "SELECT message, data::text FROM deployment_events WHERE deployment_id = $1 AND type = 'gate'", d.ID).Scan(&message, &data); err != nil {
		t.Fatalf("read gate event: %v", err)
	}
	if message != "health pending" {
		t.Errorf("event message = %q", message)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(data), &got); err != nil {
		t.Fatalf("decode event data %s: %v", data, err)
	}
	want := map[string]string{"gate": "health", "type": "health", "phase": "after", "status": "pending"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("event data %s = %q, want %q", k, got[k], v)
		}
	}
}

func TestRecordGateResultRepeatedPending(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreate(t, st, newDeployment("web"), 0)
	mustRecord(t, st, gateResult(d.ID, "health", core.GatePending))
	backdateGate(t, st, d.ID, "health")
	before, err := st.ListGateResults(t.Context(), d.ID)
	if err != nil {
		t.Fatalf("ListGateResults: %v", err)
	}

	again := gateResult(d.ID, "health", core.GatePending)
	again.Message = "still waiting"
	stored, changed := mustRecord(t, st, again)
	if changed {
		t.Error("repeated pending reported changed")
	}
	if !stored.StartedAt.Equal(before[0].StartedAt) {
		t.Errorf("StartedAt moved from %v to %v", before[0].StartedAt, stored.StartedAt)
	}
	if !stored.UpdatedAt.After(before[0].UpdatedAt) {
		t.Errorf("UpdatedAt %v did not advance past %v", stored.UpdatedAt, before[0].UpdatedAt)
	}
	if stored.UpdatedAt.Sub(stored.StartedAt) < time.Hour {
		t.Errorf("UpdatedAt - StartedAt = %v, want at least an hour", stored.UpdatedAt.Sub(stored.StartedAt))
	}
	if stored.Message != "still waiting" {
		t.Errorf("message = %q, want the latest", stored.Message)
	}
	if n := countGateEvents(t, st, d.ID); n != 1 {
		t.Errorf("gate events = %d, want 1", n)
	}
}

func TestRecordGateResultTransitions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		from         core.GateStatus
		to           core.GateStatus
		changed      bool
		finished     bool
		keepFinished bool
		resetStart   bool
	}{
		{name: "pending to passed", from: core.GatePending, to: core.GatePassed, changed: true, finished: true},
		{name: "pending to failed", from: core.GatePending, to: core.GateFailed, changed: true, finished: true},
		{name: "pending to skipped", from: core.GatePending, to: core.GateSkipped, changed: true, finished: true},
		{name: "passed again", from: core.GatePassed, to: core.GatePassed, finished: true, keepFinished: true},
		{name: "failed again", from: core.GateFailed, to: core.GateFailed, finished: true, keepFinished: true},
		{name: "passed to failed", from: core.GatePassed, to: core.GateFailed, changed: true, finished: true},
		{name: "passed to pending", from: core.GatePassed, to: core.GatePending, changed: true, resetStart: true},
		{name: "failed to pending", from: core.GateFailed, to: core.GatePending, changed: true, resetStart: true},
		{name: "skipped to pending", from: core.GateSkipped, to: core.GatePending, changed: true, resetStart: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			d := mustCreate(t, st, newDeployment("web"), 0)
			mustRecord(t, st, gateResult(d.ID, "health", tt.from))
			backdateGate(t, st, d.ID, "health")
			before, err := st.ListGateResults(t.Context(), d.ID)
			if err != nil {
				t.Fatalf("ListGateResults: %v", err)
			}
			first := before[0]
			if tt.from.Terminal() != (first.FinishedAt != nil) {
				t.Fatalf("initial %s FinishedAt = %v", tt.from, first.FinishedAt)
			}

			stored, changed := mustRecord(t, st, gateResult(d.ID, "health", tt.to))
			if changed != tt.changed {
				t.Errorf("changed = %v, want %v", changed, tt.changed)
			}
			if stored.Status != tt.to {
				t.Errorf("status = %s, want %s", stored.Status, tt.to)
			}
			if (stored.FinishedAt != nil) != tt.finished {
				t.Fatalf("FinishedAt = %v, want set %v", stored.FinishedAt, tt.finished)
			}
			if tt.finished {
				kept := first.FinishedAt != nil && stored.FinishedAt.Equal(*first.FinishedAt)
				if kept != tt.keepFinished {
					t.Errorf("FinishedAt kept = %v, want %v (before %v, after %v)", kept, tt.keepFinished, first.FinishedAt, stored.FinishedAt)
				}
				if stored.FinishedAt.Before(stored.StartedAt) {
					t.Errorf("FinishedAt %v before StartedAt %v", stored.FinishedAt, stored.StartedAt)
				}
			}
			reset := !stored.StartedAt.Equal(first.StartedAt)
			if reset != tt.resetStart {
				t.Errorf("StartedAt reset = %v, want %v (before %v, after %v)", reset, tt.resetStart, first.StartedAt, stored.StartedAt)
			}
			if tt.resetStart && stored.UpdatedAt.Sub(stored.StartedAt) > time.Minute {
				t.Errorf("reset StartedAt %v is far from UpdatedAt %v", stored.StartedAt, stored.UpdatedAt)
			}
			wantEvents := 1
			if tt.changed {
				wantEvents = 2
			}
			if n := countGateEvents(t, st, d.ID); n != wantEvents {
				t.Errorf("gate events = %d, want %d", n, wantEvents)
			}
		})
	}
}

func TestRecordGateResultEvidence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		evidence json.RawMessage
		want     map[string]any
	}{
		{name: "nil", evidence: nil, want: map[string]any{}},
		{name: "empty", evidence: json.RawMessage{}, want: map[string]any{}},
		{name: "object", evidence: json.RawMessage(`{"job":"verify-1","attempt":2}`), want: map[string]any{"job": "verify-1", "attempt": float64(2)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			d := mustCreate(t, st, newDeployment("web"), 0)
			r := gateResult(d.ID, "health", core.GatePending)
			r.Evidence = tt.evidence
			stored, _ := mustRecord(t, st, r)
			listed, err := st.ListGateResults(t.Context(), d.ID)
			if err != nil {
				t.Fatalf("ListGateResults: %v", err)
			}
			for _, raw := range []json.RawMessage{stored.Evidence, listed[0].Evidence} {
				var got map[string]any
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatalf("decode evidence %s: %v", raw, err)
				}
				if len(got) != len(tt.want) {
					t.Errorf("evidence = %v, want %v", got, tt.want)
				}
				for k, v := range tt.want {
					if got[k] != v {
						t.Errorf("evidence %s = %v, want %v", k, got[k], v)
					}
				}
			}
		})
	}
}

func TestRecordGateResultRejectsInvalidInput(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreate(t, st, newDeployment("web"), 0)
	tests := []struct {
		name    string
		mutate  func(*core.GateResult)
		wantErr string
	}{
		{name: "zero deployment", mutate: func(r *core.GateResult) { r.DeploymentID = 0 }, wantErr: "invalid deployment id 0"},
		{name: "negative deployment", mutate: func(r *core.GateResult) { r.DeploymentID = -1 }, wantErr: "invalid deployment id -1"},
		{name: "blank name", mutate: func(r *core.GateResult) { r.Name = " " }, wantErr: "gate name is empty"},
		{name: "blank type", mutate: func(r *core.GateResult) { r.Type = "" }, wantErr: "gate type is empty"},
		{name: "unknown phase", mutate: func(r *core.GateResult) { r.Phase = "during" }, wantErr: `unknown gate phase "during"`},
		{name: "empty phase", mutate: func(r *core.GateResult) { r.Phase = "" }, wantErr: `unknown gate phase ""`},
		{name: "unknown status", mutate: func(r *core.GateResult) { r.Status = "running" }, wantErr: `unknown gate status "running"`},
		{name: "invalid evidence", mutate: func(r *core.GateResult) { r.Evidence = json.RawMessage(`{"job":`) }, wantErr: "gate evidence is not valid JSON"},
		{name: "oversized evidence", mutate: func(r *core.GateResult) {
			r.Evidence = json.RawMessage(`"` + strings.Repeat("x", core.MaxGateEvidenceBytes) + `"`)
		}, wantErr: "over the " + strconv.Itoa(core.MaxGateEvidenceBytes) + " byte limit"},
		{name: "NUL in evidence", mutate: func(r *core.GateResult) { r.Evidence = json.RawMessage(`{"a":"\u0000"}`) }, wantErr: core.ErrGateEvidenceNUL.Error()},
		{name: "failure class on a pending gate", mutate: func(r *core.GateResult) { r.FailureClass = core.FailureConfiguration }, wantErr: `gate failure class "configuration" on a pending gate`},
		{name: "unknown failure class", mutate: func(r *core.GateResult) { r.Status, r.FailureClass = core.GateFailed, core.FailureVersion }, wantErr: `gate failure class "version" on a failed gate`},
		{name: "several problems at once", mutate: func(r *core.GateResult) { r.Name, r.Status = "", "running" }, wantErr: "gate name is empty\nunknown gate status \"running\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := gateResult(d.ID, "health-"+tt.name, core.GatePending)
			tt.mutate(&r)
			_, _, err := st.RecordGateResult(t.Context(), r, "")
			if err == nil || !strings.HasPrefix(err.Error(), "record gate result: ") || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("RecordGateResult = %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}
	if n := queryInt(t, st, "SELECT count(*) FROM gate_results"); n != 0 {
		t.Errorf("gate_results has %d rows, want 0", n)
	}
	if n := countGateEvents(t, st, d.ID); n != 0 {
		t.Errorf("gate events = %d, want 0", n)
	}
}

func TestRecordGateResultFailureClass(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreate(t, st, newDeployment("web"), 0)
	failed := gateResult(d.ID, "smoke", core.GateFailed)
	failed.FailureClass = core.FailureConfiguration
	if stored, _ := mustRecord(t, st, failed); stored.FailureClass != core.FailureConfiguration {
		t.Errorf("stored failure class = %q, want configuration", stored.FailureClass)
	}
	mustRecord(t, st, gateResult(d.ID, "health", core.GateFailed))
	results, err := st.ListGateResults(t.Context(), d.ID)
	if err != nil {
		t.Fatalf("ListGateResults: %v", err)
	}
	if len(results) != 2 || results[0].FailureClass != core.FailureConfiguration || results[1].FailureClass != "" {
		t.Errorf("listed results = %+v, want smoke failed as configuration and health without a class", results)
	}
	if stored, _ := mustRecord(t, st, gateResult(d.ID, "smoke", core.GatePending)); stored.FailureClass != "" {
		t.Errorf("failure class after a rerun = %q, want none", stored.FailureClass)
	}
}

func TestRecordGateResultUnknownDeployment(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	_, _, err := st.RecordGateResult(t.Context(), gateResult(424242, "health", core.GatePending), "")
	if !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestGateResultsCascadeWithDeployment(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreate(t, st, newDeployment("web"), 0)
	mustRecord(t, st, gateResult(d.ID, "health", core.GatePassed))
	mustExec(t, st, "DELETE FROM deployments WHERE id = $1", d.ID)
	results, err := st.ListGateResults(t.Context(), d.ID)
	if err != nil {
		t.Fatalf("ListGateResults: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("results after delete = %+v, want none", results)
	}
}

func TestListGateResultsOrderAndIsolation(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	web := mustCreate(t, st, newDeployment("web"), 0)
	api := mustCreate(t, st, newDeployment("api"), 0)

	checks := gateResult(web.ID, "checks", core.GatePassed)
	checks.Type = "checks"
	checks.Phase = core.GatePhaseBefore
	mustRecord(t, st, checks)
	mustRecord(t, st, gateResult(web.ID, "health", core.GatePending))
	mustRecord(t, st, gateResult(api.ID, "health", core.GateFailed))
	mustRecord(t, st, gateResult(web.ID, "checks", core.GatePassed))
	mustRecord(t, st, gateResult(web.ID, "soak", core.GatePending))

	results, err := st.ListGateResults(t.Context(), web.ID)
	if err != nil {
		t.Fatalf("ListGateResults: %v", err)
	}
	var names []string
	for _, r := range results {
		names = append(names, r.Name)
		if r.DeploymentID != web.ID {
			t.Errorf("result %s belongs to deployment %d", r.Name, r.DeploymentID)
		}
	}
	if want := []string{"checks", "health", "soak"}; !slices.Equal(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
	if results[0].Phase != core.GatePhaseAfter || results[0].Type != "health" {
		t.Errorf("checks row = %+v, want the latest phase and type", results[0])
	}

	empty, err := st.ListGateResults(t.Context(), 424242)
	if err != nil {
		t.Fatalf("ListGateResults(unknown): %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("unknown deployment results = %+v", empty)
	}

	quiet := mustCreate(t, st, newDeployment("wiki"), 0)
	batch, err := st.ListGateResultsFor(t.Context(), []core.DeploymentID{web.ID, api.ID, quiet.ID})
	if err != nil {
		t.Fatalf("ListGateResultsFor: %v", err)
	}
	if len(batch) != 2 || len(batch[api.ID]) != 1 || batch[api.ID][0].Status != core.GateFailed {
		t.Errorf("batch = %+v, want web and api only", batch)
	}
	if !reflect.DeepEqual(batch[web.ID], results) {
		t.Errorf("batch for %d = %+v, want %+v", web.ID, batch[web.ID], results)
	}
	if none, err := st.ListGateResultsFor(t.Context(), nil); err != nil || len(none) != 0 {
		t.Errorf("ListGateResultsFor(nil) = %+v, %v", none, err)
	}
}

func TestRecordGateResultInTransaction(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreate(t, st, newDeployment("web"), 0)
	errRollback := errors.New("roll back")

	err := st.InTx(t.Context(), func(tx *store.Store) error {
		if _, _, err := tx.RecordGateResult(t.Context(), gateResult(d.ID, "health", core.GatePassed), ""); err != nil {
			return err
		}
		results, err := tx.ListGateResults(t.Context(), d.ID)
		if err != nil {
			return err
		}
		if len(results) != 1 {
			t.Errorf("results inside transaction = %d, want 1", len(results))
		}
		return errRollback
	})
	if !errors.Is(err, errRollback) {
		t.Fatalf("InTx = %v, want %v", err, errRollback)
	}
	results, err := st.ListGateResults(t.Context(), d.ID)
	if err != nil {
		t.Fatalf("ListGateResults: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("results after rollback = %+v, want none", results)
	}
	if n := countGateEvents(t, st, d.ID); n != 0 {
		t.Errorf("gate events after rollback = %d, want 0", n)
	}

	err = st.InTx(t.Context(), func(tx *store.Store) error {
		_, _, err := tx.RecordGateResult(t.Context(), gateResult(d.ID, "health", core.GatePassed), "")
		return err
	})
	if err != nil {
		t.Fatalf("InTx: %v", err)
	}
	if n := countGateEvents(t, st, d.ID); n != 1 {
		t.Errorf("gate events after commit = %d, want 1", n)
	}
}

func TestRecordGateResultCleansMessage(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreate(t, st, newDeployment("web"), 0)
	tests := []struct {
		name    string
		message string
		want    string
	}{
		{name: "NUL removed", message: "a\x00b", want: "ab"},
		{name: "invalid UTF-8 replaced", message: "a\xffb", want: "a\uFFFDb"},
		{name: "truncated", message: strings.Repeat("a", core.MaxGateMessageBytes+5), want: strings.Repeat("a", core.MaxGateMessageBytes)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := gateResult(d.ID, "health-"+tt.name, core.GatePending)
			r.Message = tt.message
			stored, _ := mustRecord(t, st, r)
			if stored.Message != tt.want {
				t.Errorf("message = %q, want %q", stored.Message, tt.want)
			}
		})
	}
}

func TestRecordGateResultConcurrentWriters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		prepare  core.GateStatus
		statuses []core.GateStatus
		changes  int
	}{
		{name: "first pending", statuses: []core.GateStatus{core.GatePending}, changes: 1},
		{name: "first verdict", statuses: []core.GateStatus{core.GatePassed}, changes: 1},
		{name: "pending to verdict", prepare: core.GatePending, statuses: []core.GateStatus{core.GatePassed}, changes: 1},
		{name: "repeated pending", prepare: core.GatePending, statuses: []core.GateStatus{core.GatePending}, changes: 0},
		{name: "alternating", statuses: []core.GateStatus{core.GatePending, core.GatePassed}},
	}
	const gatesPerDeployment, writersPerGate = 10, 8
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			d := mustCreate(t, st, newDeployment("web"), 0)
			names := make([]string, gatesPerDeployment)
			for i := range names {
				names[i] = fmt.Sprintf("gate-%d", i)
				if tt.prepare != "" {
					mustRecord(t, st, gateResult(d.ID, names[i], tt.prepare))
				}
			}
			eventsBefore := countGateEvents(t, st, d.ID)

			var (
				wg      sync.WaitGroup
				mu      sync.Mutex
				changes = map[string]int{}
			)
			for _, name := range names {
				for w := range writersPerGate {
					status := tt.statuses[w%len(tt.statuses)]
					wg.Go(func() {
						_, changed, err := st.RecordGateResult(t.Context(), gateResult(d.ID, name, status), "")
						if err != nil {
							t.Errorf("RecordGateResult(%s %s): %v", name, status, err)
							return
						}
						if changed {
							mu.Lock()
							changes[name]++
							mu.Unlock()
						}
					})
				}
			}
			wg.Wait()

			total := 0
			for _, name := range names {
				total += changes[name]
				if len(tt.statuses) == 1 && changes[name] != tt.changes {
					t.Errorf("%s changed %d times, want %d", name, changes[name], tt.changes)
				}
			}
			if events := countGateEvents(t, st, d.ID) - eventsBefore; events != total {
				t.Errorf("gate events = %d, want one per reported change (%d)", events, total)
			}
			if n := queryInt(t, st, "SELECT count(*) FROM gate_results WHERE deployment_id = $1", d.ID); n != gatesPerDeployment {
				t.Errorf("gate_results rows = %d, want %d", n, gatesPerDeployment)
			}
		})
	}
}

func gateStatusOf(t *testing.T, st *store.Store, id core.DeploymentID, name string) (core.GateStatus, bool) {
	t.Helper()
	var (
		status   core.GateStatus
		finished bool
	)
	if err := store.QueryRowSQL(t.Context(), st, "SELECT status, finished_at IS NOT NULL FROM gate_results WHERE deployment_id = $1 AND name = $2", id, name).Scan(&status, &finished); err != nil {
		t.Fatalf("read gate %s of deployment %d: %v", name, id, err)
	}
	return status, finished
}

func TestEndingADeploymentSettlesItsPendingGates(t *testing.T) {
	t.Parallel()

	tests := []struct {
		to   core.State
		want core.GateStatus
	}{
		{to: core.StateFailed, want: core.GateNotEvaluated},
		{to: core.StateCancelled, want: core.GateNotEvaluated},
		{to: core.StateSuperseded, want: core.GateNotEvaluated},
		{to: core.StateSkipped, want: core.GateNotEvaluated},
		{to: core.StateSucceeded, want: core.GatePending},
		{to: core.StateVerifying, want: core.GatePending},
	}
	st := storetest.Open(t)
	for _, tt := range tests {
		t.Run(string(tt.to), func(t *testing.T) {
			t.Parallel()
			d := mustCreate(t, st, newDeployment("app-"+string(tt.to)), 0)
			mustRecord(t, st, gateResult(d.ID, "checks", core.GatePassed))
			mustRecord(t, st, gateResult(d.ID, "health", core.GatePending))
			mustAdvance(t, st, d, tt.to)

			if status, finished := gateStatusOf(t, st, d.ID, "health"); status != tt.want || finished != (tt.want != core.GatePending) {
				t.Errorf("health = %s, finished %v; want %s", status, finished, tt.want)
			}
			if status, _ := gateStatusOf(t, st, d.ID, "checks"); status != core.GatePassed {
				t.Errorf("checks = %s, want passed", status)
			}
			results, err := st.ListGateResults(t.Context(), d.ID)
			if err != nil || len(results) != 2 || results[1].Message != "health is pending" {
				t.Errorf("ListGateResults = %+v, %v; want the last message kept", results, err)
			}
		})
	}
}

func TestRecordGateResultAfterTheDeploymentEnded(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustAdvance(t, st, mustCreate(t, st, newDeployment("blog"), 0), core.StateCancelled)

	stored, changed := mustRecord(t, st, gateResult(d.ID, "window", core.GatePending))
	if stored.Status != core.GateNotEvaluated || stored.FinishedAt == nil || !changed {
		t.Errorf("pending after the end = %+v, changed %v; want not_evaluated", stored, changed)
	}
	if _, changed := mustRecord(t, st, gateResult(d.ID, "window", core.GatePending)); changed {
		t.Error("pending again changed the settled gate")
	}
	if stored, _ := mustRecord(t, st, gateResult(d.ID, "window", core.GatePassed)); stored.Status != core.GatePassed {
		t.Errorf("passed after the end = %s, want passed", stored.Status)
	}

	active := mustCreate(t, st, newDeployment("shop"), 0)
	if stored, _ := mustRecord(t, st, gateResult(active.ID, "window", core.GatePending)); stored.Status != core.GatePending {
		t.Errorf("pending on a queued deployment = %s", stored.Status)
	}
}

func TestRecordGateResultRacingTheEnd(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	for range 20 {
		d := mustCreate(t, st, newDeployment("blog"), 0)
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, _, err := st.RecordGateResult(t.Context(), gateResult(d.ID, "health", core.GatePending), ""); err != nil {
				t.Errorf("RecordGateResult: %v", err)
			}
		})
		wg.Go(func() {
			if _, err := st.TransitionDeployment(t.Context(), store.Transition{ID: d.ID, From: core.StateQueued, To: core.StateCancelled, Actor: "user"}); err != nil {
				t.Errorf("TransitionDeployment: %v", err)
			}
		})
		wg.Wait()
		if status, _ := gateStatusOf(t, st, d.ID, "health"); status != core.GateNotEvaluated {
			t.Fatalf("health = %s after racing the cancel, want not_evaluated", status)
		}
	}
}

func postedAt(t *testing.T, st *store.Store, id core.DeploymentID, name string) bool {
	t.Helper()
	var posted bool
	if err := store.QueryRowSQL(t.Context(), st, "SELECT posted_at IS NOT NULL FROM gate_results WHERE deployment_id = $1 AND name = $2", id, name).Scan(&posted); err != nil {
		t.Fatalf("read posted_at of gate %s of deployment %d: %v", name, id, err)
	}
	return posted
}

func mustMarkPosted(t *testing.T, st *store.Store, id core.DeploymentID, name string, status core.GateStatus) {
	t.Helper()
	if err := st.MarkGatePosted(t.Context(), id, name, status, core.GatePostAccepted); err != nil {
		t.Fatalf("MarkGatePosted: %v", err)
	}
}

func TestMarkGatePosted(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreate(t, st, newDeployment("blog"), 0)
	mustRecord(t, st, gateResult(d.ID, "health", core.GatePending))

	mustMarkPosted(t, st, d.ID, "health", core.GatePassed)
	if postedAt(t, st, d.ID, "health") {
		t.Error("a post of another status marked the gate posted")
	}
	mustMarkPosted(t, st, d.ID, "health", core.GatePending)
	if !postedAt(t, st, d.ID, "health") {
		t.Error("the gate is not marked posted")
	}
	mustRecord(t, st, gateResult(d.ID, "health", core.GatePending))
	if !postedAt(t, st, d.ID, "health") {
		t.Error("the same status again cleared the mark")
	}
	mustRecord(t, st, gateResult(d.ID, "health", core.GatePassed))
	if postedAt(t, st, d.ID, "health") {
		t.Error("a new status kept the mark")
	}
	mustMarkPosted(t, st, d.ID, "health", core.GatePassed)
	var first string
	if err := store.QueryRowSQL(t.Context(), st, "SELECT posted_at::text FROM gate_results WHERE deployment_id = $1 AND name = 'health'", d.ID).Scan(&first); err != nil {
		t.Fatalf("read posted_at: %v", err)
	}
	if err := st.MarkGatePosted(t.Context(), d.ID, "health", core.GatePassed, core.GatePostRefused); err != nil {
		t.Fatalf("MarkGatePosted again: %v", err)
	}
	var again, outcome string
	if err := store.QueryRowSQL(t.Context(), st, "SELECT posted_at::text, post_outcome FROM gate_results WHERE deployment_id = $1 AND name = 'health'", d.ID).Scan(&again, &outcome); err != nil || again != first || outcome != string(core.GatePostAccepted) {
		t.Errorf("after a second post = %s %s, %v; want the first mark %s accepted kept", again, outcome, err, first)
	}
	mustRecord(t, st, gateResult(d.ID, "window", core.GatePending))
	mustMarkPosted(t, st, d.ID, "window", core.GatePending)
	mustAdvance(t, st, d, core.StateCancelled)
	if postedAt(t, st, d.ID, "window") || !postedAt(t, st, d.ID, "health") {
		t.Error("ending the deployment kept the mark of the settled gate or cleared a finished one")
	}
	if err := st.MarkGatePosted(t.Context(), d.ID+1000, "health", core.GatePassed, core.GatePostRefused); err != nil {
		t.Errorf("MarkGatePosted of an unknown deployment = %v", err)
	}
}

func TestSettleEndedGates(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	legacy := func(d core.Deployment, to core.State) core.Deployment {
		t.Helper()
		d = mustCreate(t, st, d, 0)
		mustRecord(t, st, gateResult(d.ID, "health", core.GatePending))
		d = mustAdvance(t, st, d, to)
		mustExec(t, st, "UPDATE gate_results SET status = 'pending', finished_at = NULL, posted_at = now() WHERE deployment_id = $1", d.ID)
		return d
	}
	failed := legacy(newDeployment("blog"), core.StateFailed)
	skipped := legacy(newDeployment("shop"), core.StateSkipped)
	succeeded := legacy(newDeployment("wiki"), core.StateSucceeded)
	old := legacy(newDeployment("feed"), core.StateCancelled)
	mustExec(t, st, "UPDATE deployments SET finished_at = now() - interval '8 days' WHERE id = $1", old.ID)
	active := mustCreate(t, st, newDeployment("tags"), 0)
	mustRecord(t, st, gateResult(active.ID, "health", core.GatePending))

	n, err := st.SettleEndedGates(t.Context(), 7*24*time.Hour)
	if err != nil || n != 2 {
		t.Fatalf("SettleEndedGates = %d, %v; want 2", n, err)
	}
	for d, want := range map[core.DeploymentID]core.GateStatus{failed.ID: core.GateNotEvaluated, skipped.ID: core.GateNotEvaluated, succeeded.ID: core.GatePending, old.ID: core.GatePending, active.ID: core.GatePending} {
		if got, _ := gateStatusOf(t, st, d, "health"); got != want {
			t.Errorf("health of %d = %s, want %s", d, got, want)
		}
	}
	if postedAt(t, st, failed.ID, "health") {
		t.Error("settling kept the mark of a pending status")
	}
	if n, err := st.SettleEndedGates(t.Context(), 7*24*time.Hour); err != nil || n != 0 {
		t.Errorf("SettleEndedGates again = %d, %v; want 0", n, err)
	}
}

func TestEndedWithUnpostedGates(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	record := func(d core.Deployment, name string, phase core.GatePhase, status core.GateStatus) {
		t.Helper()
		r := gateResult(d.ID, name, status)
		r.Phase = phase
		mustRecord(t, st, r)
	}
	ended := func(d core.Deployment, to core.State, statuses ...core.GateStatus) core.Deployment {
		t.Helper()
		d = mustCreate(t, st, d, 0)
		for i, status := range statuses {
			record(d, fmt.Sprintf("gate-%d", i), core.GatePhaseAfter, status)
		}
		return mustAdvance(t, st, d, to)
	}
	fresh := func(app string) core.Deployment { return deploymentOf(app, randomSHA(t)) }
	failed := ended(fresh("blog"), core.StateFailed, core.GatePassed, core.GatePending)
	cancelled := ended(fresh("shop"), core.StateCancelled, core.GatePending)
	superseded := ended(fresh("wiki"), core.StateSuperseded, core.GatePending)
	skipped := ended(fresh("mail"), core.StateSkipped, core.GatePending)
	verdicts := ended(fresh("docs"), core.StateFailed, core.GatePassed, core.GateFailed)
	succeeded := ended(fresh("chat"), core.StateSucceeded, core.GatePassed, core.GatePending)
	ended(fresh("hush"), core.StateFailed, core.GatePending, core.GatePassed)
	old := ended(fresh("feed"), core.StateFailed, core.GatePending, core.GatePassed)
	mustExec(t, st, "UPDATE deployments SET finished_at = now() - interval '8 days' WHERE id = $1", old.ID)

	posted := ended(fresh("post"), core.StateFailed, core.GatePending, core.GatePassed, core.GateSkipped)
	mustMarkPosted(t, st, posted.ID, "gate-0", core.GateNotEvaluated)
	mustMarkPosted(t, st, posted.ID, "gate-1", core.GatePassed)
	if err := st.MarkGatePosted(t.Context(), posted.ID, "gate-2", core.GateSkipped, core.GatePostRefused); err != nil {
		t.Fatalf("MarkGatePosted: %v", err)
	}

	legacy := ended(fresh("news"), core.StateFailed, core.GatePending)
	mustExec(t, st, "UPDATE gate_results SET status = 'pending', finished_at = NULL WHERE deployment_id = $1", legacy.ID)

	retried := ended(fresh("blog"), core.StateFailed, core.GatePending)
	ended(deploymentOf("blog", retried.Commit.SHA), core.StateFailed)

	partly := ended(fresh("maps"), core.StateFailed, core.GatePending, core.GatePending)
	later := mustCreate(t, st, deploymentOf("maps", partly.Commit.SHA), 0)
	record(later, "gate-0", core.GatePhaseStaging, core.GatePending)
	record(later, "gate-1", core.GatePhaseAfter, core.GatePending)

	owned := ended(fresh("tide"), core.StateFailed, core.GatePending, core.GatePassed)
	owner := mustCreate(t, st, deploymentOf("tide", owned.Commit.SHA), 0)
	record(owner, "gate-0", core.GatePhaseAfter, core.GatePending)
	record(owner, "gate-1", core.GatePhaseAfter, core.GatePending)

	active := mustCreate(t, st, fresh("tags"), 0)
	record(active, "health", core.GatePhaseAfter, core.GatePending)
	mustAdvance(t, st, active, core.StateVerifying)

	order := []core.Deployment{succeeded, verdicts, owned, partly, retried, legacy, posted, skipped, superseded, cancelled, failed}
	for i, d := range order {
		mustExec(t, st, "UPDATE deployments SET finished_at = now() - make_interval(mins => $2) WHERE id = $1", d.ID, i)
	}
	apps := []string{"blog", "shop", "wiki", "mail", "docs", "chat", "feed", "post", "news", "maps", "tide", "tags"}

	unposted := func(within time.Duration, limit int, want ...core.Deployment) []core.PendingGates {
		t.Helper()
		got, err := st.EndedWithUnpostedGates(t.Context(), apps, within, limit)
		if err != nil {
			t.Fatalf("EndedWithUnpostedGates(%s, %d): %v", within, limit, err)
		}
		var ids, wantIDs []core.DeploymentID
		for _, p := range got {
			ids = append(ids, p.Deployment.ID)
			for _, r := range p.Results {
				if r.DeploymentID != p.Deployment.ID {
					t.Errorf("deployment %d result = %+v", p.Deployment.ID, r)
				}
			}
		}
		for _, d := range want {
			wantIDs = append(wantIDs, d.ID)
		}
		if !slices.Equal(ids, wantIDs) {
			t.Fatalf("EndedWithUnpostedGates(%s, %d) = %v, want %v, newest first", within, limit, ids, wantIDs)
		}
		return got
	}

	got := unposted(7*24*time.Hour, 10, succeeded, verdicts, partly, retried, legacy, skipped, superseded, cancelled, failed)
	for i, want := range map[int][]string{
		0: {"gate-0=passed"},
		1: {"gate-0=passed", "gate-1=failed"},
		2: {"gate-0=not_evaluated"},
		4: {"gate-0=pending"},
		8: {"gate-0=passed", "gate-1=not_evaluated"},
	} {
		if statuses := gateStatuses(got[i].Results); !slices.Equal(statuses, want) {
			t.Errorf("gates of %d = %v, want %v", got[i].Deployment.ID, statuses, want)
		}
	}
	if want, err := st.GetDeployment(t.Context(), failed.ID); err != nil || !reflect.DeepEqual(got[8].Deployment, want) {
		t.Errorf("deployment = %+v, want %+v (%v)", got[8].Deployment, want, err)
	}
	unposted(7*24*time.Hour, 2, succeeded, verdicts)
	unposted(210*time.Second, 10, succeeded, verdicts, partly)
	if got, err := st.EndedWithUnpostedGates(t.Context(), []string{"shop", "wiki"}, 7*24*time.Hour, 10); err != nil || len(got) != 2 {
		t.Errorf("EndedWithUnpostedGates(shop, wiki) = %+v, %v; want only their deployments", got, err)
	}

	for _, p := range got {
		for _, r := range p.Results {
			mustMarkPosted(t, st, r.DeploymentID, r.Name, r.Status)
		}
	}
	unposted(7*24*time.Hour, 10)
}

func gateStatuses(results []core.GateResult) []string {
	var out []string
	for _, r := range results {
		out = append(out, r.Name+"="+string(r.Status))
	}
	return out
}

func gateNames(results []core.GateResult) []string {
	var names []string
	for _, r := range results {
		names = append(names, r.Name)
	}
	return names
}

func TestEndedWithUnpostedGatesUsesTheUnpostedIndexes(t *testing.T) {
	t.Parallel()

	plan := queryPlan(t, store.EndedWithUnpostedGatesSQL, 7*24*time.Hour, 50, []string{"blog"})
	for _, index := range []string{"gate_results_unposted_idx", "gate_results_unposted_verdicts_idx"} {
		if !strings.Contains(plan, index) {
			t.Errorf("plan does not use %s:\n%s", index, plan)
		}
	}
}

func TestUnpostedVerdictsBackfill(t *testing.T) {
	t.Parallel()

	st := openUnmigrated(t, storetest.DatabaseURL(t))
	ctx := t.Context()
	if err := store.MigrateTo(ctx, st, 28); err != nil {
		t.Fatalf("MigrateTo(28): %v", err)
	}
	deployment := func(state string, finished bool) int64 {
		t.Helper()
		id, err := insertRaw(t, st, "web", validRaw())
		if err != nil {
			t.Fatalf("insert: %v", err)
		}
		if finished {
			mustExec(t, st, "UPDATE deployments SET state = $2, started_at = now() - interval '1 day', finished_at = now() - interval '1 day' WHERE id = $1", id, state)
		} else {
			mustExec(t, st, "UPDATE deployments SET state = $2, started_at = now() WHERE id = $1", id, state)
		}
		return id
	}
	gate := func(id int64, name, status, posted string) {
		t.Helper()
		mustExec(t, st, `INSERT INTO gate_results (deployment_id, name, type, phase, status, finished_at, posted_at, post_outcome, updated_at)
VALUES ($1, $2, 'health', 'after', $3, CASE WHEN $3 = 'pending' THEN NULL ELSE now() - interval '1 day' END,
        CASE WHEN $4 = '' THEN NULL ELSE now() - interval '2 hours' END, NULLIF($4, ''), '2026-01-02T03:04:05Z')`, id, name, status, posted)
	}
	succeeded, failed, verifying := deployment("succeeded", true), deployment("failed", true), deployment("verifying", false)
	gate(succeeded, "health", "passed", "")
	gate(succeeded, "soak", "skipped", "")
	gate(failed, "health", "failed", "")
	gate(failed, "checks", "passed", "accepted")
	gate(failed, "soak", "not_evaluated", "")
	gate(verifying, "checks", "passed", "")
	gate(verifying, "health", "pending", "")
	if err := store.MigrateTo(ctx, st, 29); err != nil {
		t.Fatalf("MigrateTo(29): %v", err)
	}
	for _, tt := range []struct {
		id   int64
		gate string
		want string
	}{
		{succeeded, "health", "finished"},
		{succeeded, "soak", "finished"},
		{failed, "health", "finished"},
		{failed, "checks", "accepted"},
		{failed, "soak", "unposted"},
		{verifying, "checks", "unposted"},
		{verifying, "health", "unposted"},
	} {
		var got string
		var kept bool
		if err := store.QueryRowSQL(ctx, st, `
SELECT CASE WHEN posted_at IS NULL THEN 'unposted' WHEN posted_at = finished_at AND post_outcome IS NULL THEN 'finished' ELSE coalesce(post_outcome, '?') END,
       updated_at = '2026-01-02T03:04:05Z'
FROM gate_results WHERE deployment_id = $1 AND name = $2`, tt.id, tt.gate).Scan(&got, &kept); err != nil {
			t.Fatalf("read gate %s of deployment %d: %v", tt.gate, tt.id, err)
		}
		if got != tt.want || !kept {
			t.Errorf("gate %s of deployment %d = %s (updated_at kept %t), want %s", tt.gate, tt.id, got, kept, tt.want)
		}
	}
}

func TestMarkingAGatePostedKeepsItsUpdatedAt(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreate(t, st, newDeployment("blog"), 0)
	first, _ := mustRecord(t, st, gateResult(d.ID, "soak", core.GatePending))
	mustMarkPosted(t, st, d.ID, "soak", core.GatePending)
	results, err := st.ListGateResults(t.Context(), d.ID)
	if err != nil || len(results) != 1 || !results[0].UpdatedAt.Equal(first.UpdatedAt) {
		t.Fatalf("after the mark = %+v, %v; want updated_at %s kept", results, err, first.UpdatedAt)
	}
	again, _ := mustRecord(t, st, gateResult(d.ID, "soak", core.GatePending))
	if !again.UpdatedAt.After(first.UpdatedAt) {
		t.Errorf("updated_at = %s after an identical pending result, want it after %s", again.UpdatedAt, first.UpdatedAt)
	}
	if !postedAt(t, st, d.ID, "soak") {
		t.Error("an identical pending result cleared the mark")
	}
}

func TestRefusedGateStatusesAreNotPostedAgain(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreate(t, st, newDeployment("blog"), 0)
	mustRecord(t, st, gateResult(d.ID, "health", core.GatePending))
	mustRecord(t, st, gateResult(d.ID, "soak", core.GatePending))
	mustAdvance(t, st, d, core.StateFailed)
	if err := st.MarkGatePosted(t.Context(), d.ID, "health", core.GateNotEvaluated, core.GatePostRefused); err != nil {
		t.Fatalf("MarkGatePosted: %v", err)
	}
	var outcome string
	if err := store.QueryRowSQL(t.Context(), st, "SELECT post_outcome FROM gate_results WHERE deployment_id = $1 AND name = 'health'", d.ID).Scan(&outcome); err != nil || outcome != string(core.GatePostRefused) {
		t.Errorf("post_outcome = %q, %v; want refused", outcome, err)
	}
	got, err := st.EndedWithUnpostedGates(t.Context(), []string{"blog"}, time.Hour, 10)
	if err != nil || len(got) != 1 || !slices.Equal(gateNames(got[0].Results), []string{"soak"}) {
		t.Errorf("EndedWithUnpostedGates = %+v, %v; want only soak", got, err)
	}
}
