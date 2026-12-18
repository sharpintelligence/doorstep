package cli

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func TestEngineStoreRetryState(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	sha := strings.Repeat("4", 40)
	d, _, err := st.EnqueueDeployment(t.Context(), core.Deployment{
		Target: core.AppTarget("blog"), Kind: core.KindDeploy, Source: core.SourceWebhook, RequestedBy: "octocat",
		Commit: core.Commit{Repository: "example-user/blog", SHA: sha},
		Image:  core.ImageRef{Repository: "ghcr.io/example-user/blog", Tag: sha},
	}, core.PriorityNormal)
	if err != nil {
		t.Fatalf("EnqueueDeployment: %v", err)
	}
	steps := []struct {
		from, to core.State
		data     string
	}{
		{core.StateQueued, core.StateResolving, ""},
		{core.StateResolving, core.StatePinning, ""},
		{core.StatePinning, core.StateSyncing, ""},
		{core.StateSyncing, core.StateSyncing, `{"sync_reason":"repository_unreachable","retry":{"attempt":1,"delay_ms":60000,"max_attempts":4}}`},
		{core.StateSyncing, core.StateSyncing, `{"sync_reason":"progressing","retry":{"attempt":2,"delay_ms":120000,"max_attempts":4}}`},
	}
	for _, s := range steps {
		tr := store.Transition{ID: d.ID, From: s.from, To: s.to, Actor: "doorstep"}
		if s.data != "" {
			tr.Data = json.RawMessage(s.data)
		}
		if _, err := st.TransitionDeployment(t.Context(), tr); err != nil {
			t.Fatalf("TransitionDeployment(%s -> %s): %v", s.from, s.to, err)
		}
	}
	got, err := engineStore{store: st}.RetryState(t.Context(), d.ID)
	want := engine.RetryState{Retries: 2, Delay: 2 * time.Minute, MaxAttempts: 4, Unreachable: 1}
	if err != nil || got != want {
		t.Errorf("RetryState = %+v, %v; want %+v", got, err, want)
	}
}
