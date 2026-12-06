package rollback_test

import (
	"errors"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/rollback"
)

func newSourceRefService(t *testing.T, f *fakeRepo, pins bool) *rollback.Service {
	t.Helper()
	svc, err := rollback.New(rollback.Options{Repository: f, PinsSourceRef: func(target core.Target) bool { return pins && target == blog }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc
}

func TestRollbackWithSourceRefTellsCommitsWithOneDigestApart(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pins    bool
		to      func(v1 core.Deployment) *core.DeploymentID
		wantErr error
	}{
		{name: "previous version", pins: true},
		{name: "named deployment", pins: true, to: func(v1 core.Deployment) *core.DeploymentID { return idPtr(v1.ID) }},
		{name: "previous version without the option", wantErr: core.ErrNoRollbackTarget},
		{name: "named deployment without the option", to: func(v1 core.Deployment) *core.DeploymentID { return idPtr(v1.ID) }, wantErr: core.ErrInvalidRollback},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeRepo()
			v1 := f.add(deployment(blog, core.StateSucceeded, sha1, digestA))
			v2 := f.add(deployment(blog, core.StateSucceeded, sha2, digestA))
			req := rollback.Request{Target: blog, Actor: alice}
			if tt.to != nil {
				req.ToDeployment = tt.to(v1)
			}

			got, err := newSourceRefService(t, f, tt.pins).Rollback(t.Context(), req)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Rollback() error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Rollback: %v", err)
			}
			if got.To.ID != v1.ID || got.RolledBack.ID != v2.ID || got.Rollback.Commit.SHA != sha1 || got.Rollback.Digest != digestA {
				t.Errorf("rollback = %+v to %d, want deployment %d at %s", got.Rollback, got.To.ID, v1.ID, sha1)
			}
			if got.Block == nil || got.Block.Digest != "" || got.Block.Commit.SHA != sha2 {
				t.Errorf("block = %+v, want only commit %s blocked, not the digest both commits share", got.Block, sha2)
			}
		})
	}
}

func TestAutomaticWithSourceRefSkipsCommitBlockedTargets(t *testing.T) {
	t.Parallel()

	for _, pins := range []bool{true, false} {
		f := newFakeRepo()
		v1 := f.add(deployment(blog, core.StateSucceeded, sha1, digestA))
		v2 := f.add(deployment(blog, core.StateSucceeded, sha2, digestB))
		f.addBlock(core.Block{Target: blog, Commit: core.Commit{SHA: sha2}, CreatedBy: "user:bob"})
		bad := f.add(failing(sha3, digestC))
		want := v2.ID
		if pins {
			want = v1.ID
		}

		got, err := newSourceRefService(t, f, pins).Automatic(t.Context(), automaticRequest(bad, (&failRecorder{}).fail(bad)))
		if err != nil {
			t.Fatalf("Automatic: %v", err)
		}
		if got.Plan.To == nil || got.Plan.To.ID != want {
			t.Errorf("pins source ref %t: plan.To = %+v, want deployment %d", pins, got.Plan.To, want)
		}
	}
}

func TestAutomaticWithSourceRefTellsCommitsWithOneDigestApart(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		pins        bool
		badSHA      string
		wantOutcome rollback.Outcome
	}{
		{name: "another commit with the same digest", pins: true, badSHA: sha2, wantOutcome: rollback.OutcomeQueued},
		{name: "the same commit and digest", pins: true, badSHA: sha1, wantOutcome: rollback.OutcomeSameVersion},
		{name: "another commit without the option", badSHA: sha2, wantOutcome: rollback.OutcomeSameVersion},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeRepo()
			v1 := f.add(deployment(blog, core.StateSucceeded, sha1, digestA))
			bad := f.add(failing(tt.badSHA, digestA))
			rec := &failRecorder{}

			got, err := newSourceRefService(t, f, tt.pins).Automatic(t.Context(), automaticRequest(bad, rec.fail(bad)))
			if err != nil {
				t.Fatalf("Automatic: %v", err)
			}
			if got.Plan.Outcome != tt.wantOutcome || got.Plan.To == nil || got.Plan.To.ID != v1.ID {
				t.Fatalf("plan = %+v, want %s to deployment %d", got.Plan, tt.wantOutcome, v1.ID)
			}
			if tt.wantOutcome != rollback.OutcomeQueued {
				return
			}
			if got.Plan.Rollback == nil || got.Plan.Rollback.Commit.SHA != sha1 {
				t.Errorf("rollback = %+v, want commit %s", got.Plan.Rollback, sha1)
			}
			if got.Block == nil || got.Block.Digest != "" || got.Block.Commit.SHA != tt.badSHA {
				t.Errorf("block = %+v, want only commit %s blocked", got.Block, tt.badSHA)
			}
		})
	}
}

func TestAutomaticTreatsPromotedDeploymentsAsTheSameVersion(t *testing.T) {
	t.Parallel()

	for _, pins := range []bool{false, true} {
		f := newFakeRepo()
		v1 := f.add(deployment(blog, core.StateSucceeded, sha1, digestA))
		bad := f.add(failing(sha2, ""))
		bad.Image = core.ImageRef{}
		rec := &failRecorder{}

		got, err := newSourceRefService(t, f, pins).Automatic(t.Context(), automaticRequest(bad, rec.fail(bad)))
		if err != nil {
			t.Fatalf("pins=%t: Automatic: %v", pins, err)
		}
		if got.Plan.Outcome != rollback.OutcomeSameVersion || got.Plan.To == nil || got.Plan.To.ID != v1.ID {
			t.Errorf("pins=%t: plan = %+v, want %s to deployment %d", pins, got.Plan, rollback.OutcomeSameVersion, v1.ID)
		}
		if got.Plan.Rollback != nil || got.Block != nil {
			t.Errorf("pins=%t: rollback = %+v, block = %+v, want neither", pins, got.Plan.Rollback, got.Block)
		}
	}
}
