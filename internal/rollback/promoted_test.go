package rollback_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/rollback"
)

var ntfy = core.Target{App: "ntfy", Environment: "prod"}

const (
	chartPath  = "kubernetes/apps/ntfy/Chart.yaml"
	valuesPath = "kubernetes/apps/ntfy/values.yaml"
	extraPath  = "kubernetes/apps/ntfy/extra.yaml"
)

func blob(c byte) string {
	return strings.Repeat(string(c), 40)
}

type fakeContents struct {
	mu       sync.Mutex
	contents map[string]core.Content
	err      error
	reads    int
}

func (f *fakeContents) Promoted(t core.Target) bool {
	return t == ntfy
}

func (f *fakeContents) Content(_ context.Context, _ core.Target, sha string) (core.Content, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.err != nil {
		return nil, f.err
	}
	return f.contents[sha], nil
}

func (f *fakeRepo) addPromoted(d core.Deployment) core.Deployment {
	d.Target = ntfy
	d.Commit.Repository = "acme/homelab"
	return f.insert(d)
}

func promotedDeployment(state core.State, sha string, content core.Content) core.Deployment {
	return core.Deployment{State: state, Commit: core.Commit{SHA: sha}, PinCommitSHA: shaOf('f'), ContentVersion: content.Version()}
}

type promotedHistory struct {
	v1, v2, docs, v3 core.Deployment
	contents         *fakeContents
}

func seedPromoted(f *fakeRepo) promotedHistory {
	c1 := core.Content{chartPath: blob('a'), valuesPath: blob('b')}
	c2 := core.Content{chartPath: blob('c'), valuesPath: blob('b')}
	c3 := core.Content{chartPath: blob('d'), valuesPath: blob('e'), extraPath: blob('f')}
	contents := &fakeContents{contents: map[string]core.Content{sha1: c1, sha2: c2, sha3: c2, sha4: c3}}
	return promotedHistory{
		v1:       f.addPromoted(promotedDeployment(core.StateSucceeded, sha1, c1)),
		v2:       f.addPromoted(promotedDeployment(core.StateSucceeded, sha2, c2)),
		docs:     f.addPromoted(promotedDeployment(core.StateSucceeded, sha3, c2)),
		v3:       f.addPromoted(promotedDeployment(core.StateSucceeded, sha4, c3)),
		contents: contents,
	}
}

func newPromotedService(t *testing.T, f *fakeRepo, contents rollback.Contents) *rollback.Service {
	t.Helper()
	svc, err := rollback.New(rollback.Options{Repository: f, Contents: contents})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc
}

func TestRollbackPromotedApp(t *testing.T) {
	t.Parallel()

	f := newFakeRepo()
	h := seedPromoted(f)
	svc := newPromotedService(t, f, h.contents)

	res, err := svc.Rollback(t.Context(), rollback.Request{Target: ntfy, Actor: alice, Reason: "ntfy is down"})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if res.RolledBack.ID != h.v3.ID || res.To.ID != h.docs.ID {
		t.Fatalf("rolled back %d to %d, want %d to %d", res.RolledBack.ID, res.To.ID, h.v3.ID, h.docs.ID)
	}
	rb := res.Rollback
	if rb.Kind != core.KindRollback || !rb.Promoted() || rb.Commit.SHA != sha3 || rb.Digest != "" || *rb.RollbackOfID != h.v3.ID {
		t.Errorf("rollback deployment = %+v", rb)
	}
	wantFiles := []core.BlockFile{{Path: chartPath, Blob: blob('d')}, {Path: extraPath, Blob: blob('f')}, {Path: valuesPath, Blob: blob('e')}}
	if res.Block == nil || res.Block.Commit.SHA != sha4 || res.Block.Digest != "" || !reflect.DeepEqual(res.Block.Files, wantFiles) {
		t.Fatalf("block = %+v, want the files of %s that differ from %s", res.Block, sha4, sha3)
	}
	if res.Block.RollbackID == nil || *res.Block.RollbackID != rb.ID {
		t.Errorf("block rollback id = %v, want %d", res.Block.RollbackID, rb.ID)
	}
}

func TestRollbackPromotedAppTargets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		request func(h promotedHistory) rollback.Request
		wantTo  func(h promotedHistory) core.DeploymentID
		wantErr error
	}{
		{
			name:    "explicit earlier version",
			request: func(h promotedHistory) rollback.Request { return rollback.Request{ToDeployment: &h.v1.ID} },
			wantTo:  func(h promotedHistory) core.DeploymentID { return h.v1.ID },
		},
		{
			name:    "explicit current deployment",
			request: func(h promotedHistory) rollback.Request { return rollback.Request{ToDeployment: &h.v3.ID} },
			wantErr: core.ErrInvalidRollback,
		},
		{
			name:    "a digest",
			request: func(promotedHistory) rollback.Request { return rollback.Request{ToDigest: digestA} },
			wantErr: core.ErrInvalidRollback,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeRepo()
			h := seedPromoted(f)
			svc := newPromotedService(t, f, h.contents)
			req := tt.request(h)
			req.Target, req.Actor = ntfy, alice
			res, err := svc.Rollback(t.Context(), req)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("Rollback() error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil || res.To.ID != tt.wantTo(h) {
				t.Fatalf("Rollback() to %d, %v; want %d", res.To.ID, err, tt.wantTo(h))
			}
		})
	}
}

func TestRollbackPromotedAppSkipsTheCurrentContent(t *testing.T) {
	t.Parallel()

	f := newFakeRepo()
	h := seedPromoted(f)
	again := f.addPromoted(promotedDeployment(core.StateSucceeded, sha5, h.contents.contents[sha4]))
	h.contents.contents[sha5] = h.contents.contents[sha4]
	svc := newPromotedService(t, f, h.contents)
	res, err := svc.Rollback(t.Context(), rollback.Request{Target: ntfy, Actor: alice})
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if res.RolledBack.ID != again.ID || res.To.ID != h.docs.ID {
		t.Errorf("rolled back %d to %d, want %d to %d past %d, which runs the same content", res.RolledBack.ID, res.To.ID, again.ID, h.docs.ID, h.v3.ID)
	}
}

func TestRollbackPromotedAppNeedsItsContent(t *testing.T) {
	t.Parallel()

	f := newFakeRepo()
	h := seedPromoted(f)
	h.contents.err = errors.New("github is down")
	svc := newPromotedService(t, f, h.contents)
	if _, err := svc.Rollback(t.Context(), rollback.Request{Target: ntfy, Actor: alice}); err == nil || !strings.Contains(err.Error(), "github is down") {
		t.Fatalf("Rollback() error = %v, want the content read error", err)
	}
	if got := f.snapshot(); len(got.deployments) != 4 || len(got.blocks) != 0 {
		t.Errorf("state after a failed read = %d deployments, %d blocks; want nothing written", len(got.deployments), len(got.blocks))
	}
}

func TestAutomaticRollbackOfAPromotedApp(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		bad         func(h promotedHistory) core.Content
		readErr     error
		wantOutcome rollback.Outcome
		wantFiles   []core.BlockFile
		wantCommit  bool
	}{
		{
			name:        "queued with a content block",
			bad:         func(promotedHistory) core.Content { return core.Content{chartPath: blob('9'), valuesPath: blob('e')} },
			wantOutcome: rollback.OutcomeQueued,
			wantFiles:   []core.BlockFile{{Path: chartPath, Blob: blob('9')}, {Path: extraPath}},
			wantCommit:  true,
		},
		{
			name:        "same version",
			bad:         func(h promotedHistory) core.Content { return h.contents.contents[sha4] },
			wantOutcome: rollback.OutcomeSameVersion,
		},
		{
			name:        "content unreadable blocks the commit",
			bad:         func(promotedHistory) core.Content { return core.Content{chartPath: blob('9')} },
			readErr:     errors.New("github is down"),
			wantOutcome: rollback.OutcomeQueued,
			wantCommit:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeRepo()
			h := seedPromoted(f)
			badContent := tt.bad(h)
			h.contents.contents[shaOf('9')] = badContent
			h.contents.err = tt.readErr
			bad := f.addPromoted(promotedDeployment(core.StateVerifying, shaOf('9'), badContent))
			svc := newPromotedService(t, f, h.contents)
			rec := &failRecorder{}
			res, err := svc.Automatic(t.Context(), automaticRequest(bad, rec.fail(bad)))
			if err != nil {
				t.Fatalf("Automatic: %v", err)
			}
			if res.Plan.Outcome != tt.wantOutcome {
				t.Fatalf("outcome = %s, want %s", res.Plan.Outcome, tt.wantOutcome)
			}
			if tt.wantOutcome != rollback.OutcomeQueued {
				if res.Block != nil || res.Plan.To == nil || res.Plan.To.ID != h.v3.ID {
					t.Errorf("plan = %+v block %+v, want the target %d and no block", res.Plan, res.Block, h.v3.ID)
				}
				return
			}
			if res.Plan.To.ID != h.v3.ID || res.Plan.Rollback == nil || res.Plan.Rollback.Commit.SHA != sha4 {
				t.Fatalf("plan = %+v, want a rollback to %d", res.Plan, h.v3.ID)
			}
			if tt.wantCommit != (res.Block != nil && res.Block.Commit.SHA == bad.Commit.SHA) || (res.Block != nil && !reflect.DeepEqual(res.Block.Files, tt.wantFiles)) {
				t.Errorf("block = %+v, want commit %s with files %+v", res.Block, bad.Commit.SHA, tt.wantFiles)
			}
		})
	}
}

func TestHoldingMatchesEveryBlockedFile(t *testing.T) {
	t.Parallel()

	f := newFakeRepo()
	block := f.addBlock(core.Block{
		Target: ntfy, Commit: core.Commit{Repository: "acme/homelab", SHA: sha4}, CreatedBy: "system:doorstep",
		Files: []core.BlockFile{{Path: chartPath, Blob: blob('d')}, {Path: extraPath}},
	})
	svc := newPromotedService(t, f, &fakeContents{})
	tests := []struct {
		name    string
		content core.Content
		want    bool
	}{
		{name: "unrelated change beside the blocked files", content: core.Content{chartPath: blob('d'), valuesPath: blob('1')}, want: true},
		{name: "a blocked file changed", content: core.Content{chartPath: blob('2')}},
		{name: "a deleted file restored", content: core.Content{chartPath: blob('d'), extraPath: blob('3')}},
	}
	for _, tt := range tests {
		got, found, err := svc.Holding(t.Context(), ntfy, tt.content)
		if err != nil || found != tt.want || (found && got.ID != block.ID) {
			t.Errorf("%s: Holding() = %d, %v, %v; want found %v", tt.name, got.ID, found, err, tt.want)
		}
	}
}
