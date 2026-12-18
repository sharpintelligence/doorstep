package promote

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/gitops"
)

type logTrees struct {
	commits map[string]github.GitCommit
	trees   map[string][]github.TreeEntry
}

func (f logTrees) ReadCommit(_ context.Context, _ gitops.DeployBranch, sha string) (github.GitCommit, error) {
	c, ok := f.commits[sha]
	if !ok {
		return github.GitCommit{}, github.ErrCommitNotFound
	}
	return c, nil
}

func (f logTrees) ReadTree(_ context.Context, _ gitops.DeployBranch, sha string) ([]github.TreeEntry, error) {
	return f.trees[sha], nil
}

type fakeRestorer struct {
	restorable bool
	restored   []core.Block
	calls      int
}

func (f *fakeRestorer) Restorable(context.Context, core.Target) (bool, error) {
	f.calls++
	return f.restorable, nil
}

func (f *fakeRestorer) RestoreBlocks(_ context.Context, _ core.Target, blocks []core.Block) ([]core.Block, error) {
	f.restored = append(f.restored, blocks...)
	return blocks, nil
}

func appTree(root string, chart, values byte) map[string][]github.TreeEntry {
	return map[string][]github.TreeEntry{
		root:           {treeEntry("apps", root+"-apps")},
		root + "-apps": {treeEntry("ntfy", root+"-ntfy")},
		root + "-ntfy": {blobEntry("Chart.yaml", chart), blobEntry("values.yaml", values)},
	}
}

func promotion(sha, tree, parent string, t gitops.Trailers) github.GitCommit {
	t.App = "ntfy"
	if t.AppCommit == (core.Commit{}) {
		t.AppCommit = core.Commit{Repository: homelab, SHA: shaD}
	}
	trailers, _ := t.Format()
	return github.GitCommit{SHA: sha, Tree: tree, Parents: []string{parent}, Message: "subject\n\n" + trailers}
}

func TestRestoreRebuildsActiveBlocksFromTheLog(t *testing.T) {
	t.Parallel()

	x := core.Commit{Repository: homelab, SHA: shaA}
	y := core.Commit{Repository: homelab, SHA: shaB}
	h := func(c byte) string { return strings.Repeat(string(c), 40) }
	commits := map[string]github.GitCommit{
		shaA:   {SHA: shaA, Tree: "tx"},
		shaB:   {SHA: shaB, Tree: "ty"},
		shaC:   {SHA: shaC, Tree: "ty"},
		h('0'): promotion(h('0'), "t0", h('9'), gitops.Trailers{BlockCommits: []core.Commit{{Repository: homelab, SHA: shaC}}}),
		h('5'): promotion(h('5'), "t4", h('4'), gitops.Trailers{Deployment: 6, Kind: core.KindDeploy, BlockCommits: []core.Commit{{Repository: "someone/else", SHA: shaC}}}),
		h('1'): promotion(h('1'), "t1", h('0'), gitops.Trailers{Deployment: 2, Kind: core.KindDeploy, AppCommit: x}),
		h('2'): promotion(h('2'), "t2", h('1'), gitops.Trailers{Deployment: 3, Kind: core.KindRollback, BlockCommits: []core.Commit{x}}),
		h('3'): promotion(h('3'), "t3", h('2'), gitops.Trailers{Deployment: 4, Kind: core.KindDeploy, BlockCommits: []core.Commit{y}}),
		h('4'): promotion(h('4'), "t4", h('3'), gitops.Trailers{Deployment: 5, Kind: core.KindDeploy, UnblockCommits: []core.Commit{x}}),
	}
	trees := map[string][]github.TreeEntry{}
	for root, files := range map[string][2]byte{"tx": {'x', 'v'}, "ty": {'c', 'y'}, "t1": {'x', 'v'}, "t2": {'c', 'v'}, "t3": {'c', 'v'}, "t4": {'c', 'w'}} {
		for k, v := range appTree(root, files[0], files[1]) {
			trees[k] = v
		}
	}
	restorer := &fakeRestorer{restorable: true}
	svc, err := New(Options{
		Apps:         []App{{Target: ntfy, Branch: gitops.DeployBranch{App: "ntfy", Repository: homelab, Main: "main"}, Paths: []string{"apps/ntfy"}}},
		Branches:     &fakeBranches{heads: map[string]gitops.DeployHead{"deploy/ntfy": {SHA: h('5')}}},
		Trees:        logTrees{commits: commits, trees: trees},
		Applications: fakeApplications{},
		Git:          fakeGit{main: shaC},
		Compare:      (&fakeCompare{}).compare,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	svc.RestoreBlocksWith(restorer)
	if _, err := svc.Candidate(t.Context(), ntfy, shaC); err != nil {
		t.Fatalf("Candidate: %v", err)
	}
	want := []core.Block{{
		Target:         ntfy,
		Commit:         y,
		Files:          []core.BlockFile{{Path: "apps/ntfy/values.yaml", Blob: h('y')}},
		Reason:         "restored from deploy/ntfy commit " + h('3'),
		BlockCommitSHA: h('3'),
	}}
	if !reflect.DeepEqual(restorer.restored, want) {
		t.Errorf("restored = %+v, want %+v", restorer.restored, want)
	}
	if _, err := svc.Candidate(t.Context(), ntfy, shaC); err != nil || restorer.calls != 1 {
		t.Errorf("second Candidate: %v after %d restore checks, want one check per process", err, restorer.calls)
	}
}

func TestRestoreReadsAnotherAppsPinCommitAsAnOrdinaryMainCommit(t *testing.T) {
	t.Parallel()

	y := core.Commit{Repository: homelab, SHA: shaB}
	h := func(c byte) string { return strings.Repeat(string(c), 40) }
	selfPin, _ := gitops.Trailers{
		App:          "doorstep",
		Deployment:   64,
		Kind:         core.KindRollback,
		AppCommit:    core.Commit{Repository: homelab, SHA: shaD},
		BlockCommits: []core.Commit{{Repository: homelab, SHA: shaA}},
	}.Format()
	commits := map[string]github.GitCommit{
		shaA:   {SHA: shaA, Tree: "tx"},
		shaB:   {SHA: shaB, Tree: "ty"},
		h('0'): promotion(h('0'), "t0", h('9'), gitops.Trailers{Deployment: 2, Kind: core.KindDeploy, BlockCommits: []core.Commit{{Repository: homelab, SHA: shaA}}}),
		h('1'): {SHA: h('1'), Tree: "t1", Parents: []string{h('0')}, Message: "rollback(doorstep): pin\n\n" + selfPin},
		h('2'): promotion(h('2'), "t2", h('1'), gitops.Trailers{Deployment: 3, Kind: core.KindDeploy, BlockCommits: []core.Commit{y}}),
	}
	trees := map[string][]github.TreeEntry{}
	for root, files := range map[string][2]byte{"tx": {'x', 'v'}, "ty": {'c', 'y'}, "t0": {'c', 'v'}, "t1": {'c', 'v'}, "t2": {'c', 'v'}} {
		for k, v := range appTree(root, files[0], files[1]) {
			trees[k] = v
		}
	}
	restorer := &fakeRestorer{restorable: true}
	svc, err := New(Options{
		Apps:         []App{{Target: ntfy, Branch: gitops.DeployBranch{App: "ntfy", Repository: homelab, Main: "main"}, Paths: []string{"apps/ntfy"}}},
		Branches:     &fakeBranches{heads: map[string]gitops.DeployHead{"deploy/ntfy": {SHA: h('2')}}},
		Trees:        logTrees{commits: commits, trees: trees},
		Applications: fakeApplications{},
		Git:          fakeGit{main: shaC, ancestors: map[[2]string]bool{{h('1'), shaC}: true}},
		Compare:      (&fakeCompare{}).compare,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	svc.RestoreBlocksWith(restorer)
	if _, err := svc.Candidate(t.Context(), ntfy, shaC); err != nil {
		t.Fatalf("Candidate: %v", err)
	}
	want := []core.Block{{
		Target:         ntfy,
		Commit:         y,
		Files:          []core.BlockFile{{Path: "apps/ntfy/values.yaml", Blob: h('y')}},
		Reason:         "restored from deploy/ntfy commit " + h('2'),
		BlockCommitSHA: h('2'),
	}}
	if !reflect.DeepEqual(restorer.restored, want) {
		t.Errorf("restored = %+v, want %+v", restorer.restored, want)
	}
}

func TestRestoreSkipsTheCutOffCommitOfALongLog(t *testing.T) {
	t.Parallel()

	commits := map[string]github.GitCommit{shaA: {SHA: shaA, Tree: "tx"}}
	sha := func(i int) string { return fmt.Sprintf("%040x", i+1) }
	for i := range maxLogDepth + 5 {
		var t gitops.Trailers
		t.Deployment, t.Kind = core.DeploymentID(i+1), core.KindDeploy
		if i == maxLogDepth-1 {
			t.BlockCommits = []core.Commit{{Repository: homelab, SHA: shaA}}
		}
		commits[sha(i)] = promotion(sha(i), "t1", sha(i+1), t)
	}
	trees := appTree("t1", '1', '2')
	for k, v := range appTree("tx", '3', '2') {
		trees[k] = v
	}
	restorer := &fakeRestorer{restorable: true}
	svc, err := New(Options{
		Apps:         []App{{Target: ntfy, Branch: gitops.DeployBranch{App: "ntfy", Repository: homelab, Main: "main"}, Paths: []string{"apps/ntfy"}}},
		Branches:     &fakeBranches{heads: map[string]gitops.DeployHead{"deploy/ntfy": {SHA: sha(0)}}},
		Trees:        logTrees{commits: commits, trees: trees},
		Applications: fakeApplications{},
		Git:          fakeGit{main: shaC},
		Compare:      (&fakeCompare{}).compare,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	svc.RestoreBlocksWith(restorer)
	if _, err := svc.Candidate(t.Context(), ntfy, shaC); err != nil {
		t.Fatalf("Candidate: %v", err)
	}
	if len(restorer.restored) != 0 {
		t.Errorf("restored = %+v, want nothing rebuilt from the commit where the walk stopped", restorer.restored)
	}
}
