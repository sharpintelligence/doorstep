package engine_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deployable"
	"github.com/sharpintelligence/doorstep/internal/engine"
	"github.com/sharpintelligence/doorstep/internal/github"
)

const (
	releasedSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	codeSHA     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	docsSHA     = "cccccccccccccccccccccccccccccccccccccccc"
)

type fakeCompare struct {
	mu          sync.Mutex
	comparisons map[string]github.FileComparison
	err         error
	calls       []string
}

func (f *fakeCompare) set(base, head string, status github.Comparison, paths ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	files := make([]github.ChangedFile, 0, len(paths))
	for _, p := range paths {
		files = append(files, github.ChangedFile{Path: p})
	}
	f.comparisons[base+"..."+head] = github.FileComparison{Status: status, Files: files}
}

func (f *fakeCompare) compare(_ context.Context, _, base, head string) (github.FileComparison, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, base+"..."+head)
	if f.err != nil {
		return github.FileComparison{}, f.err
	}
	c, ok := f.comparisons[base+"..."+head]
	if !ok {
		return github.FileComparison{}, github.ErrCommitNotFound
	}
	return c, nil
}

func (f *fakeCompare) compared() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type checker struct {
	baselines   deployable.Baselines
	compare     deployable.Compare
	ignorePaths []string
}

func (c checker) NothingDeployable(ctx context.Context, d core.Deployment, log *slog.Logger) (engine.Skip, bool) {
	skip, ok := deployable.Check(ctx, deployable.Request{
		Target: d.Target, Commit: d.Commit, IgnorePaths: c.ignorePaths,
		Baselines: c.baselines, Compare: c.compare, Logger: log,
	})
	if !ok {
		return engine.Skip{}, false
	}
	return engine.Skip{Baseline: skip.Baseline, Reason: skip.Reason(), Files: skip.Files()}, true
}

func skipHarness() (*harness, *fakeCompare) {
	h := newHarness()
	fc := &fakeCompare{comparisons: map[string]github.FileComparison{}}
	h.options.Changes = checker{baselines: h.store, compare: fc.compare, ignorePaths: []string{"README.md", "docs/**"}}
	h.store.add(in(core.StateSucceeded, deployAt(releasedSHA)))
	fc.set(releasedSHA, codeSHA, github.ComparisonAhead, "main.go")
	fc.set(releasedSHA, docsSHA, github.ComparisonAhead, "main.go", "README.md")
	fc.set(codeSHA, docsSHA, github.ComparisonAhead, "README.md", "docs/setup.md")
	return h, fc
}

func deployAt(sha string) core.Deployment {
	d := deploy()
	d.Commit.SHA = sha
	d.Image.Tag = sha
	return d
}

func TestQueuedDocsDeploySkippedOnceItsPredecessorSucceeds(t *testing.T) {
	t.Parallel()

	h, fc := skipHarness()
	code := h.store.add(deployAt(codeSHA))
	docs := h.store.add(deployAt(docsSHA))

	if _, err := h.run(t, t.Context(), code.ID); err != nil {
		t.Fatalf("Handle code deploy: %v", err)
	}
	if got := h.store.deployment(code.ID).State; got != core.StateSucceeded {
		t.Fatalf("code deploy = %s, want succeeded", got)
	}
	resolved := h.resolver.calls()
	notes := len(h.notifier.all())

	result, err := h.run(t, t.Context(), docs.ID)
	if err != nil || result != (engine.Result{}) {
		t.Fatalf("Handle docs deploy = %+v, %v", result, err)
	}
	got := h.store.deployment(docs.ID)
	if got.State != core.StateSkipped || got.SupersededByID != nil {
		t.Fatalf("docs deploy = %s superseded by %v, want skipped", got.State, got.SupersededByID)
	}
	if got.Digest != "" || got.PinCommitSHA != "" {
		t.Errorf("docs deploy lineage = digest %q pin %q, want none", got.Digest, got.PinCommitSHA)
	}
	if h.resolver.calls() != resolved || len(h.pins.pinRequests()) != 1 {
		t.Errorf("docs deploy resolved or pinned: resolves %d -> %d, pins %d", resolved, h.resolver.calls(), len(h.pins.pinRequests()))
	}
	last := h.store.recorded()[len(h.store.recorded())-1]
	wantReason := "No code changes since #" + strconv.FormatInt(int64(code.ID), 10) + ", which is already running. 2 files changed: README.md, docs/setup.md."
	if last.ID != docs.ID || last.From != core.StateQueued || last.To != core.StateSkipped || last.Message != wantReason || last.Actor != engine.Actor || last.SupersededByID != nil {
		t.Errorf("last transition = %+v, want queued -> skipped %q", last, wantReason)
	}
	added := h.notifier.all()[notes:]
	if len(added) != 1 || added[0].Kind != core.NotificationDeploySkipped || added[0].Message != wantReason || added[0].Deployment.ID != docs.ID {
		t.Errorf("docs notifications = %+v, want one skipped with the reason", added)
	}
	if got := h.metrics.skippedApps(); !slices.Equal(got, []string{"blog"}) {
		t.Errorf("skipped metrics = %v, want [blog]", got)
	}
	if got := h.metrics.outcomes(); !slices.Equal(got, []engine.Outcome{engine.OutcomeSucceeded, engine.OutcomeSkipped}) {
		t.Errorf("finished metrics = %v", got)
	}
	if got := h.metrics.startedApps(); !slices.Equal(got, []string{"blog"}) {
		t.Errorf("started metrics = %v, want only the code deploy", got)
	}
	if got := fc.compared(); !slices.Equal(got, []string{releasedSHA + "..." + codeSHA, codeSHA + "..." + docsSHA}) {
		t.Errorf("compared = %v", got)
	}
}

func TestQueuedDocsDeployRunsWhenItsPredecessorFailed(t *testing.T) {
	t.Parallel()

	h, fc := skipHarness()
	code := h.store.add(deployAt(codeSHA))
	docs := h.store.add(deployAt(docsSHA))
	h.gates.set(core.GatePhaseBefore, failedGate("window", "closed"), core.GateOutcome{Status: core.GatePassed})

	if _, err := h.run(t, t.Context(), code.ID); err != nil {
		t.Fatalf("Handle code deploy: %v", err)
	}
	if got := h.store.deployment(code.ID).State; got != core.StateFailed {
		t.Fatalf("code deploy = %s, want failed", got)
	}
	if _, err := h.run(t, t.Context(), docs.ID); err != nil {
		t.Fatalf("Handle docs deploy: %v", err)
	}
	if got := h.store.deployment(docs.ID); got.State != core.StateSucceeded || got.SupersededByID != nil {
		t.Fatalf("docs deploy = %s superseded by %v, want succeeded", got.State, got.SupersededByID)
	}
	if got := fc.compared(); !slices.Contains(got, releasedSHA+"..."+docsSHA) {
		t.Errorf("compared = %v, want the docs commit compared with the last success", got)
	}
	if got := h.metrics.skippedApps(); len(got) != 0 {
		t.Errorf("skipped metrics = %v, want none", got)
	}
}

func TestQueuedDeploysThatAreNeverSkipped(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		edit     func(h *harness, d *core.Deployment)
		priority core.Priority
	}{
		{name: "api deploy", edit: func(_ *harness, d *core.Deployment) { d.Source = core.SourceAPI }},
		{name: "cli deploy", edit: func(_ *harness, d *core.Deployment) { d.Source = core.SourceCLI }},
		{name: "system deploy", edit: func(_ *harness, d *core.Deployment) { d.Source = core.SourceSystem }},
		{name: "urgent webhook deploy", edit: func(*harness, *core.Deployment) {}, priority: core.PriorityUrgent},
		{
			name: "rollback",
			edit: func(h *harness, d *core.Deployment) {
				bad := h.store.add(in(core.StateFailed, deployAt(releasedSHA)))
				d.Kind = core.KindRollback
				d.Digest = digestOld
				d.RollbackOfID = &bad.ID
			},
			priority: core.PriorityRollback,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h, fc := skipHarness()
			h.store.add(in(core.StateSucceeded, deployAt(codeSHA)))
			d := deployAt(docsSHA)
			tt.edit(h, &d)
			queued := h.store.add(d)

			claim := engine.Claim{Deployment: queued, Attempt: 1, Priority: tt.priority, LeaseHolder: worker}
			if _, err := h.engine(t).Handle(t.Context(), claim); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if got := h.store.deployment(queued.ID).State; got != core.StateSucceeded {
				t.Errorf("deployment = %s, want succeeded", got)
			}
			if got := fc.compared(); len(got) != 0 {
				t.Errorf("compared = %v, want no comparison", got)
			}
		})
	}
}

func TestQueuedDeployRunsWhenItCannotBeShownToChangeNothing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(h *harness, fc *fakeCompare)
	}{
		{name: "mixed change", setup: func(*harness, *fakeCompare) {}},
		{name: "compare error", setup: func(h *harness, fc *fakeCompare) {
			h.store.add(in(core.StateSucceeded, deployAt(codeSHA)))
			fc.err = errors.New("github is down")
		}},
		{name: "baseline error", setup: func(h *harness, _ *fakeCompare) {
			h.store.failBaseline = errors.New("database is down")
		}},
		{name: "behind", setup: func(h *harness, fc *fakeCompare) {
			h.store.add(in(core.StateSucceeded, deployAt(codeSHA)))
			fc.set(codeSHA, docsSHA, github.ComparisonBehind, "README.md")
		}},
		{name: "diverged", setup: func(h *harness, fc *fakeCompare) {
			h.store.add(in(core.StateSucceeded, deployAt(codeSHA)))
			fc.set(codeSHA, docsSHA, github.ComparisonDiverged, "README.md")
		}},
		{name: "empty", setup: func(h *harness, fc *fakeCompare) {
			h.store.add(in(core.StateSucceeded, deployAt(codeSHA)))
			fc.set(codeSHA, docsSHA, github.ComparisonAhead)
		}},
		{name: "truncated", setup: func(h *harness, fc *fakeCompare) {
			h.store.add(in(core.StateSucceeded, deployAt(codeSHA)))
			fc.mu.Lock()
			fc.comparisons[codeSHA+"..."+docsSHA] = github.FileComparison{Status: github.ComparisonAhead, Truncated: true, Files: []github.ChangedFile{{Path: "README.md"}}}
			fc.mu.Unlock()
		}},
		{name: "renamed out of an ignored path", setup: func(h *harness, fc *fakeCompare) {
			h.store.add(in(core.StateSucceeded, deployAt(codeSHA)))
			fc.mu.Lock()
			fc.comparisons[codeSHA+"..."+docsSHA] = github.FileComparison{Status: github.ComparisonAhead, Files: []github.ChangedFile{{Path: "docs/main.go", PreviousPath: "main.go"}}}
			fc.mu.Unlock()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h, fc := skipHarness()
			tt.setup(h, fc)
			d := h.store.add(deployAt(docsSHA))

			if _, err := h.run(t, t.Context(), d.ID); err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if got := h.store.deployment(d.ID).State; got != core.StateSucceeded {
				t.Errorf("deployment = %s, want succeeded", got)
			}
			if got := h.notifier.kinds(); !slices.Equal(got, []core.NotificationKind{core.NotificationDeployStarted, core.NotificationDeploySucceeded}) {
				t.Errorf("notifications = %v", got)
			}
			if got := h.metrics.skippedApps(); len(got) != 0 {
				t.Errorf("skipped metrics = %v, want none", got)
			}
		})
	}
}

func TestSkipLosesToAConcurrentChange(t *testing.T) {
	t.Parallel()

	h, _ := skipHarness()
	h.store.add(in(core.StateSucceeded, deployAt(codeSHA)))
	d := h.store.add(deployAt(docsSHA))
	claimed := h.store.deployment(d.ID)
	h.store.setState(d.ID, core.StateCancelled)

	result, err := h.engine(t).Handle(t.Context(), engine.Claim{Deployment: claimed, Attempt: 1, LeaseHolder: worker})
	if err != nil || result != (engine.Result{}) {
		t.Fatalf("Handle = %+v, %v; want a quiet stop", result, err)
	}
	if got := h.store.deployment(d.ID).State; got != core.StateCancelled {
		t.Errorf("deployment = %s, want cancelled", got)
	}
	if got := h.notifier.kinds(); len(got) != 0 {
		t.Errorf("notifications = %v, want none", got)
	}
	if got := h.metrics.skippedApps(); len(got) != 0 {
		t.Errorf("skipped metrics = %v, want none", got)
	}
}

func TestSkipNeedsIgnorePaths(t *testing.T) {
	t.Parallel()

	h, fc := skipHarness()
	h.options.Changes = checker{baselines: h.store, compare: fc.compare}
	h.store.add(in(core.StateSucceeded, deployAt(codeSHA)))
	d := h.store.add(deployAt(docsSHA))

	if _, err := h.run(t, t.Context(), d.ID); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if got := h.store.deployment(d.ID).State; got != core.StateSucceeded {
		t.Errorf("deployment = %s, want succeeded", got)
	}
	if got := fc.compared(); len(got) != 0 {
		t.Errorf("compared = %v, want none", got)
	}
}
