package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

func TestCreateSkippedDeploymentNeedsAReason(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	if _, err := st.CreateSkippedDeployment(t.Context(), newDeployment("blog"), " \n"); err == nil {
		t.Fatal("CreateSkippedDeployment accepted an empty reason")
	}
	if n := queryInt(t, st, "SELECT count(*) FROM deployments"); n != 0 {
		t.Errorf("%d deployments after a refused skip, want 0", n)
	}
}

func TestSkippedDeploymentIsNeitherQueuedNorABaseline(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	target := core.Target{App: "blog", Environment: "prod"}
	released := mustAdvance(t, st, mustCreate(t, st, deploymentOf("blog", randomSHA(t)), 0), core.StateVerifying)
	released, err := st.TransitionDeployment(t.Context(), store.Transition{
		ID: released.ID, From: core.StateVerifying, To: core.StateSucceeded, Lineage: core.Lineage{Digest: testDigest},
	})
	if err != nil {
		t.Fatalf("succeed: %v", err)
	}
	docs := deploymentOf("blog", randomSHA(t))
	skipped, err := st.CreateSkippedDeployment(t.Context(), docs, "No code changes since #1, which is already running.")
	if err != nil {
		t.Fatalf("CreateSkippedDeployment: %v", err)
	}
	if skipped.State != core.StateSkipped || skipped.FinishedAt == nil || skipped.SkipReason != "No code changes since #1, which is already running." {
		t.Fatalf("skipped deployment = %+v", skipped)
	}

	if _, _, ok, err := st.Claim(t.Context(), "worker", time.Minute); err != nil || ok {
		t.Errorf("Claim = %v, %v, want nothing to claim", ok, err)
	}
	if baseline, found, err := st.DeployBaseline(t.Context(), target); err != nil || !found || baseline.ID != released.ID {
		t.Errorf("DeployBaseline = %d, %v, %v, want %d", baseline.ID, found, err, released.ID)
	}
	if current, err := st.CurrentDeployment(t.Context(), target); err != nil || current.ID != released.ID {
		t.Errorf("CurrentDeployment = %d, %v, want %d", current.ID, err, released.ID)
	}
	if to, err := st.LastSuccessfulDeployment(t.Context(), target, store.SuccessFilter{}); err != nil || to.ID != released.ID {
		t.Errorf("LastSuccessfulDeployment = %d, %v, want %d", to.ID, err, released.ID)
	}
	if c, found, err := st.LastDeployCommit(t.Context(), target); err != nil || !found || c.SHA != released.Commit.SHA {
		t.Errorf("LastDeployCommit = %s, %v, %v, want the released commit, not the skipped one", c.SHA, found, err)
	}
	if _, err := st.ActiveDeploymentForCommit(t.Context(), target, docs.Commit.SHA); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("ActiveDeploymentForCommit = %v, want not found", err)
	}
	again, created, err := st.EnqueueDeployment(t.Context(), docs, core.PriorityNormal)
	if err != nil || !created || again.ID == skipped.ID || again.State != core.StateQueued {
		t.Errorf("EnqueueDeployment of the skipped commit = %+v, %v, %v, want a new queued deploy", again, created, err)
	}
	page, err := st.ListDeployments(t.Context(), store.DeploymentFilter{App: "blog", States: []core.State{core.StateSkipped}})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != skipped.ID {
		t.Errorf("ListDeployments(state skipped) = %+v, %v", page.Items, err)
	}
}
