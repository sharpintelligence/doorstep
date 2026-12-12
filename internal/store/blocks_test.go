package store_test

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
	"github.com/sharpintelligence/doorstep/internal/store/storetest"
)

const (
	thirdDigest  = core.Digest("sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	pinSHA       = "1111111111111111111111111111111111111111"
	secondPinSHA = "2222222222222222222222222222222222222222"
)

var blogProd = core.Target{App: "blog", Environment: "prod"}

func newBlock(digest core.Digest, sha string) core.Block {
	b := core.Block{Target: blogProd, Digest: digest, Reason: "broke checkout", CreatedBy: "user:alice"}
	if sha != "" {
		b.Commit = core.Commit{Repository: "acme/blog", SHA: sha}
	}
	return b
}

func mustBlock(t *testing.T, st *store.Store, b core.Block) core.Block {
	t.Helper()
	got, _, err := st.CreateBlock(t.Context(), b)
	if err != nil {
		t.Fatalf("CreateBlock(%s): %v", b.Subject(), err)
	}
	return got
}

func blockIDs(blocks []core.Block) []core.BlockID {
	out := make([]core.BlockID, 0, len(blocks))
	for _, b := range blocks {
		out = append(out, b.ID)
	}
	return out
}

func TestCreateBlock(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustCreate(t, st, newDeployment("blog"), 0)

	b := newBlock(testDigest, testSHA)
	b.DeploymentID = &d.ID
	created, isNew, err := st.CreateBlock(t.Context(), b)
	if err != nil || !isNew {
		t.Fatalf("CreateBlock = %v, %v, want a new block", isNew, err)
	}
	if created.ID == 0 || created.Target != blogProd || created.Digest != testDigest || created.Commit != b.Commit ||
		created.Reason != b.Reason || created.CreatedBy != b.CreatedBy || created.DeploymentID == nil || *created.DeploymentID != d.ID ||
		created.RollbackID != nil || created.CreatedAt.IsZero() || !created.Active() || created.BlockCommitSHA != "" {
		t.Fatalf("CreateBlock = %+v", created)
	}

	rb := newDeployment("blog")
	rb.Kind = core.KindRollback
	rb.RollbackOfID = &d.ID
	rollback := mustCreate(t, st, rb, 200)
	again := newBlock(testDigest, "")
	again.Reason = "second reason"
	again.RollbackID = &rollback.ID
	existing, isNew, err := st.CreateBlock(t.Context(), again)
	if err != nil || isNew {
		t.Fatalf("CreateBlock(again) = %v, %v, want the existing block", isNew, err)
	}
	if existing.ID != created.ID || existing.Reason != "broke checkout" || existing.Commit.SHA != testSHA ||
		existing.RollbackID == nil || *existing.RollbackID != rollback.ID {
		t.Fatalf("CreateBlock(again) = %+v, want block %d with the rollback filled in", existing, created.ID)
	}
}

func TestCreateBlockMergesCommitAndDigest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		first      core.Block
		second     core.Block
		wantNew    bool
		wantDigest core.Digest
		wantSHA    string
		wantRepo   string
	}{
		{
			name:       "digest added to a commit-only block",
			first:      newBlock("", testSHA),
			second:     newBlock(testDigest, testSHA),
			wantDigest: testDigest,
			wantSHA:    testSHA,
			wantRepo:   "acme/blog",
		},
		{
			name:       "commit added to a digest-only block",
			first:      newBlock(testDigest, ""),
			second:     newBlock(testDigest, testSHA),
			wantDigest: testDigest,
			wantSHA:    testSHA,
			wantRepo:   "acme/blog",
		},
		{
			name:       "commit-only request finds a digest block of that commit",
			first:      newBlock(testDigest, testSHA),
			second:     newBlock("", testSHA),
			wantDigest: testDigest,
			wantSHA:    testSHA,
			wantRepo:   "acme/blog",
		},
		{
			name:       "another digest of the same commit is a new block",
			first:      newBlock(testDigest, testSHA),
			second:     newBlock(otherDigest, testSHA),
			wantNew:    true,
			wantDigest: otherDigest,
			wantSHA:    testSHA,
			wantRepo:   "acme/blog",
		},
		{
			name:     "digest blocked with another commit gives the commit its own block",
			first:    newBlock(testDigest, testSHA),
			second:   newBlock(testDigest, otherSHA),
			wantNew:  true,
			wantSHA:  otherSHA,
			wantRepo: "acme/blog",
		},
		{
			name:     "another commit is a new block",
			first:    newBlock("", testSHA),
			second:   newBlock("", otherSHA),
			wantNew:  true,
			wantSHA:  otherSHA,
			wantRepo: "acme/blog",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			first := mustBlock(t, st, tt.first)
			got, isNew, err := st.CreateBlock(t.Context(), tt.second)
			if err != nil {
				t.Fatalf("CreateBlock: %v", err)
			}
			if isNew != tt.wantNew || (got.ID == first.ID) == tt.wantNew {
				t.Errorf("CreateBlock = block %d new %v, first was %d, want new %v", got.ID, isNew, first.ID, tt.wantNew)
			}
			if got.Digest != tt.wantDigest || got.Commit.SHA != tt.wantSHA || got.Commit.Repository != tt.wantRepo {
				t.Errorf("CreateBlock = %+v, want digest %q commit %s@%s", got, tt.wantDigest, tt.wantRepo, tt.wantSHA)
			}
		})
	}
}

func TestCreateBlockKeepsEveryCommitOfABlockedDigest(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	first := mustBlock(t, st, newBlock(testDigest, testSHA))
	second := mustBlock(t, st, newBlock(testDigest, otherSHA))
	again, isNew, err := st.CreateBlock(t.Context(), newBlock(testDigest, otherSHA))
	if err != nil || isNew || again.ID != second.ID {
		t.Fatalf("CreateBlock(again) = block %d new %v, %v, want block %d", again.ID, isNew, err, second.ID)
	}

	blocks, err := st.ListBlocks(t.Context(), blogProd, false)
	if err != nil || len(blocks) != 2 || blocks[1].ID != first.ID || blocks[1].Digest != testDigest || blocks[1].Commit.SHA != testSHA ||
		blocks[0].Digest != "" || blocks[0].Commit.SHA != otherSHA {
		t.Errorf("blocks = %+v, %v, want the first block unchanged and a commit-only block of %s", blocks, err, otherSHA)
	}
	for _, sha := range []string{testSHA, otherSHA} {
		if _, found, err := st.Blocked(t.Context(), blogProd, core.Commit{Repository: "acme/blog", SHA: sha}); err != nil || !found {
			t.Errorf("Blocked(%s) = %v, %v, want blocked", sha, found, err)
		}
	}
	if got, found, err := st.ActiveBlock(t.Context(), blogProd, core.BlockRef{Digest: testDigest}); err != nil || !found || got.ID != first.ID {
		t.Errorf("ActiveBlock(digest) = %+v, %v, %v, want block %d", got, found, err, first.ID)
	}
}

func TestCreateBlockRejectsInvalidBlocks(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	tests := []struct {
		name  string
		block core.Block
	}{
		{name: "no subject", block: newBlock("", "")},
		{name: "bad digest", block: newBlock("sha256:abc", "")},
		{name: "no creator", block: func() core.Block { b := newBlock(testDigest, ""); b.CreatedBy = ""; return b }()},
		{name: "reason with newline", block: func() core.Block { b := newBlock(testDigest, ""); b.Reason = "a\nb"; return b }()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, _, err := st.CreateBlock(t.Context(), tt.block); !errors.Is(err, core.ErrInvalidBlock) {
				t.Fatalf("CreateBlock error = %v, want ErrInvalidBlock", err)
			}
		})
	}
	if n := queryInt(t, st, "SELECT count(*) FROM blocks"); n != 0 {
		t.Fatalf("%d blocks stored, want 0", n)
	}
}

func TestActiveBlockAndBlocked(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	withCommit := mustBlock(t, st, newBlock(testDigest, testSHA))
	commitOnly := mustBlock(t, st, newBlock("", otherSHA))
	mustBlock(t, st, newBlock(thirdDigest, ""))
	if _, err := st.ClearBlocks(t.Context(), blogProd, core.BlockRef{Digest: thirdDigest}, "user:bob"); err != nil {
		t.Fatalf("ClearBlocks: %v", err)
	}
	staging := newBlock(otherDigest, "")
	staging.Target.Environment = "staging"
	mustBlock(t, st, staging)

	tests := []struct {
		name   string
		target core.Target
		ref    core.BlockRef
		want   core.BlockID
	}{
		{name: "by digest", target: blogProd, ref: core.BlockRef{Digest: testDigest}, want: withCommit.ID},
		{name: "by commit of a digest block", target: blogProd, ref: core.BlockRef{CommitSHA: testSHA}, want: withCommit.ID},
		{name: "by commit-only block", target: blogProd, ref: core.BlockRef{CommitSHA: otherSHA}, want: commitOnly.ID},
		{name: "unblocked digest, blocked commit", target: blogProd, ref: core.BlockRef{Digest: otherDigest, CommitSHA: otherSHA}, want: commitOnly.ID},
		{name: "digest match preferred", target: blogProd, ref: core.BlockRef{Digest: testDigest, CommitSHA: otherSHA}, want: withCommit.ID},
		{name: "cleared block", target: blogProd, ref: core.BlockRef{Digest: thirdDigest}},
		{name: "other environment", target: blogProd, ref: core.BlockRef{Digest: otherDigest}},
		{name: "unknown app", target: core.Target{App: "nope", Environment: "prod"}, ref: core.BlockRef{Digest: testDigest}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, found, err := st.ActiveBlock(t.Context(), tt.target, tt.ref)
			if err != nil {
				t.Fatalf("ActiveBlock: %v", err)
			}
			if found != (tt.want != 0) || got.ID != tt.want {
				t.Fatalf("ActiveBlock = %d, %v, want %d", got.ID, found, tt.want)
			}
			if tt.ref.Digest != "" {
				return
			}
			blocked, found, err := st.Blocked(t.Context(), tt.target, core.Commit{Repository: "acme/blog", SHA: tt.ref.CommitSHA})
			if err != nil || found != (tt.want != 0) || blocked.ID != tt.want {
				t.Fatalf("Blocked = %d, %v, %v, want %d", blocked.ID, found, err, tt.want)
			}
		})
	}

	if _, _, err := st.ActiveBlock(t.Context(), blogProd, core.BlockRef{}); !errors.Is(err, core.ErrInvalidBlock) {
		t.Errorf("ActiveBlock(empty ref) error = %v, want ErrInvalidBlock", err)
	}
}

func TestClearBlocks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		ref       core.BlockRef
		wantCount int
		wantErr   error
	}{
		{name: "by digest", ref: core.BlockRef{Digest: testDigest}, wantCount: 1},
		{name: "by commit clears every block of the commit", ref: core.BlockRef{CommitSHA: testSHA}, wantCount: 2},
		{name: "not blocked", ref: core.BlockRef{Digest: thirdDigest}, wantErr: core.ErrNotFound},
		{name: "invalid ref", ref: core.BlockRef{CommitSHA: "main"}, wantErr: core.ErrInvalidBlock},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			mustBlock(t, st, newBlock(testDigest, testSHA))
			mustBlock(t, st, newBlock(otherDigest, testSHA))

			cleared, err := st.ClearBlocks(t.Context(), blogProd, tt.ref, "user:bob")
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("ClearBlocks error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil || len(cleared) != tt.wantCount {
				t.Fatalf("ClearBlocks = %d blocks, %v, want %d", len(cleared), err, tt.wantCount)
			}
			for _, b := range cleared {
				if b.Active() || b.ClearedBy != "user:bob" {
					t.Errorf("cleared block = %+v", b)
				}
			}
			if _, err := st.ClearBlocks(t.Context(), blogProd, tt.ref, "user:bob"); !errors.Is(err, core.ErrNotFound) {
				t.Errorf("second ClearBlocks error = %v, want ErrNotFound", err)
			}
		})
	}

	st := storetest.Open(t)
	if _, err := st.ClearBlocks(t.Context(), blogProd, core.BlockRef{Digest: testDigest}, " "); err == nil {
		t.Error("ClearBlocks without an actor succeeded")
	}
}

func TestListBlocks(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	first := mustBlock(t, st, newBlock(testDigest, ""))
	second := mustBlock(t, st, newBlock(otherDigest, ""))
	third := mustBlock(t, st, newBlock("", testSHA))
	if _, err := st.ClearBlocks(t.Context(), blogProd, core.BlockRef{Digest: otherDigest}, "user:bob"); err != nil {
		t.Fatalf("ClearBlocks: %v", err)
	}
	other := newBlock(testDigest, "")
	other.Target.App = "web"
	mustBlock(t, st, other)

	tests := []struct {
		name           string
		includeCleared bool
		want           []core.BlockID
	}{
		{name: "active", want: []core.BlockID{third.ID, first.ID}},
		{name: "including cleared", includeCleared: true, want: []core.BlockID{third.ID, second.ID, first.ID}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := st.ListBlocks(t.Context(), blogProd, tt.includeCleared)
			if err != nil {
				t.Fatalf("ListBlocks: %v", err)
			}
			if !slices.Equal(blockIDs(got), tt.want) {
				t.Fatalf("ListBlocks = %v, want %v", blockIDs(got), tt.want)
			}
		})
	}
	if got, err := st.ListBlocks(t.Context(), core.Target{App: "nope", Environment: "prod"}, true); err != nil || len(got) != 0 {
		t.Errorf("ListBlocks(unknown) = %v, %v, want none", got, err)
	}
	if _, err := st.ListBlocks(t.Context(), core.Target{}, false); err == nil {
		t.Error("ListBlocks(invalid target) succeeded")
	}
}

func TestListedBlocksNameTheChange(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	older := newDeployment("blog")
	older.Change = core.NewChange("Older run of the commit", 0, "")
	mustCreate(t, st, older, 0)
	newer := newDeployment("blog")
	newer.Change = core.NewChange("Add search", 41, "Add search")
	newer = mustCreate(t, st, newer, 0)
	other := newDeployment("blog")
	other.Commit.SHA = otherSHA
	other.Image.Tag = otherSHA
	other.Change = core.NewChange("Rewrite cart", 0, "")
	other = mustCreate(t, st, other, 0)

	byDeployment := newBlock(otherDigest, otherSHA)
	byDeployment.DeploymentID = &other.ID
	byDeployment = mustBlock(t, st, byDeployment)
	byCommit := mustBlock(t, st, newBlock("", testSHA))
	unknown := mustBlock(t, st, newBlock(testDigest, ""))

	want := map[core.BlockID]core.Change{byDeployment.ID: other.Change, byCommit.ID: newer.Change, unknown.ID: {}}
	listed, err := st.ListBlocks(t.Context(), blogProd, false)
	if err != nil {
		t.Fatalf("ListBlocks: %v", err)
	}
	active, err := st.ListActiveBlocks(t.Context(), 10)
	if err != nil {
		t.Fatalf("ListActiveBlocks: %v", err)
	}
	for _, got := range [][]core.Block{listed, active.Items} {
		if len(got) != len(want) {
			t.Fatalf("listed %d blocks, want %d", len(got), len(want))
		}
		for _, b := range got {
			if b.Change != want[b.ID] {
				t.Errorf("block %d Change = %+v, want %+v", b.ID, b.Change, want[b.ID])
			}
		}
	}
}

func TestCountActiveBlocks(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	if n, err := st.CountActiveBlocks(t.Context()); err != nil || n != 0 {
		t.Fatalf("CountActiveBlocks(empty) = %d, %v, want 0", n, err)
	}
	mustBlock(t, st, newBlock(testDigest, ""))
	mustBlock(t, st, newBlock(otherDigest, ""))
	staging := newBlock(testDigest, "")
	staging.Target.Environment = "staging"
	mustBlock(t, st, staging)
	if _, err := st.ClearBlocks(t.Context(), blogProd, core.BlockRef{Digest: otherDigest}, "user:bob"); err != nil {
		t.Fatalf("ClearBlocks: %v", err)
	}
	if n, err := st.CountActiveBlocks(t.Context()); err != nil || n != 2 {
		t.Errorf("CountActiveBlocks = %d, %v, want 2 across environments", n, err)
	}
}

func TestListActiveBlocks(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	if got, err := st.ListActiveBlocks(t.Context(), 10); err != nil || len(got.Items) != 0 || got.Total != 0 {
		t.Fatalf("ListActiveBlocks(empty) = %+v, %v, want none", got, err)
	}
	if _, err := st.ListActiveBlocks(t.Context(), 0); err == nil {
		t.Error("ListActiveBlocks(0) succeeded")
	}
	first := mustBlock(t, st, newBlock(testDigest, ""))
	mustBlock(t, st, newBlock(otherDigest, ""))
	if _, err := st.ClearBlocks(t.Context(), blogProd, core.BlockRef{Digest: otherDigest}, "user:bob"); err != nil {
		t.Fatalf("ClearBlocks: %v", err)
	}
	web := newBlock("", testSHA)
	web.Target.App = "web"
	web = mustBlock(t, st, web)
	staging := newBlock(testDigest, "")
	staging.Target.Environment = "staging"
	staging = mustBlock(t, st, staging)

	page, err := st.ListActiveBlocks(t.Context(), 10)
	if err != nil {
		t.Fatalf("ListActiveBlocks: %v", err)
	}
	got := page.Items
	if want := []core.BlockID{staging.ID, web.ID, first.ID}; !slices.Equal(blockIDs(got), want) || page.Total != 3 {
		t.Fatalf("ListActiveBlocks = %v of %d, want %v of 3", blockIDs(got), page.Total, want)
	}
	if got[1].Target.App != "web" || got[1].Commit.SHA != testSHA || got[2].Target != blogProd || got[2].Digest != testDigest {
		t.Errorf("ListActiveBlocks rows = %+v", got)
	}
	capped, err := st.ListActiveBlocks(t.Context(), 2)
	if err != nil || !slices.Equal(blockIDs(capped.Items), []core.BlockID{staging.ID, web.ID}) || capped.Total != 3 {
		t.Errorf("ListActiveBlocks(2) = %v of %d, %v, want the newest 2 of 3", blockIDs(capped.Items), capped.Total, err)
	}
}

func TestPendingBlockTrailersAndMarkMirrored(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	pending := func(t *testing.T) core.BlockTrailers {
		t.Helper()
		got, err := st.PendingBlockTrailers(t.Context(), blogProd)
		if err != nil {
			t.Fatalf("PendingBlockTrailers: %v", err)
		}
		return got
	}
	mark := func(t *testing.T, trailers core.BlockTrailers, sha string) {
		t.Helper()
		if err := st.MarkBlocksMirrored(t.Context(), blogProd, trailers, core.Commit{Repository: "acme/gitops", SHA: sha}, 0, ""); err != nil {
			t.Fatalf("MarkBlocksMirrored: %v", err)
		}
	}
	clear := func(t *testing.T, d core.Digest) {
		t.Helper()
		if _, err := st.ClearBlocks(t.Context(), blogProd, core.BlockRef{Digest: d}, "user:bob"); err != nil {
			t.Fatalf("ClearBlocks(%s): %v", d, err)
		}
	}
	assertPending := func(t *testing.T, wantBlocks, wantUnblocks []core.Digest) {
		t.Helper()
		got := pending(t)
		if !slices.Equal(got.Blocks, wantBlocks) || !slices.Equal(got.Unblocks, wantUnblocks) {
			t.Fatalf("pending = %+v, want blocks %v unblocks %v", got, wantBlocks, wantUnblocks)
		}
	}

	if got := pending(t); !got.IsZero() {
		t.Fatalf("pending with no blocks = %+v", got)
	}
	mustBlock(t, st, newBlock(testDigest, testSHA))
	mustBlock(t, st, newBlock("", otherSHA))
	mustBlock(t, st, newBlock(otherDigest, ""))
	assertPending(t, []core.Digest{testDigest, otherDigest}, nil)

	mark(t, core.BlockTrailers{Blocks: []core.Digest{testDigest}}, pinSHA)
	assertPending(t, []core.Digest{otherDigest}, nil)
	if n := queryInt(t, st, "SELECT count(*) FROM blocks WHERE block_commit_sha = $1", pinSHA); n != 1 {
		t.Fatalf("%d blocks mirrored in %s, want 1", n, pinSHA)
	}

	clear(t, otherDigest)
	assertPending(t, nil, nil)

	clear(t, testDigest)
	assertPending(t, nil, []core.Digest{testDigest})

	mustBlock(t, st, newBlock(testDigest, ""))
	assertPending(t, []core.Digest{testDigest}, nil)

	mark(t, core.BlockTrailers{Blocks: []core.Digest{testDigest}}, secondPinSHA)
	assertPending(t, nil, nil)
	if n := queryInt(t, st, "SELECT count(*) FROM blocks WHERE unblock_commit_sha = $1 AND cleared_at IS NOT NULL", secondPinSHA); n != 1 {
		t.Fatalf("%d moot unblocks settled, want 1", n)
	}

	clear(t, testDigest)
	assertPending(t, nil, []core.Digest{testDigest})
	mark(t, core.BlockTrailers{Unblocks: []core.Digest{testDigest}}, pinSHA)
	assertPending(t, nil, nil)

	mustBlock(t, st, newBlock(thirdDigest, ""))
	trailers := pending(t)
	clear(t, thirdDigest)
	mark(t, trailers, secondPinSHA)
	assertPending(t, nil, []core.Digest{thirdDigest})

	if err := st.MarkBlocksMirrored(t.Context(), blogProd, core.BlockTrailers{}, core.Commit{SHA: pinSHA}, 0, ""); err != nil {
		t.Errorf("MarkBlocksMirrored(nothing) = %v", err)
	}
	if err := st.MarkBlocksMirrored(t.Context(), blogProd, trailers, core.Commit{SHA: "main"}, 0, ""); err == nil {
		t.Error("MarkBlocksMirrored(bad sha) succeeded")
	}
	if err := st.MarkBlocksMirrored(t.Context(), blogProd, core.BlockTrailers{Blocks: []core.Digest{"x"}}, core.Commit{SHA: pinSHA}, 0, ""); err == nil {
		t.Error("MarkBlocksMirrored(bad digest) succeeded")
	}
}

func TestMarkBlocksMirroredNeedsTheLeaseOfItsHolder(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	d := mustEnqueue(t, st, newDeployment("blog"), core.PriorityNormal)
	mustBlock(t, st, newBlock(testDigest, ""))
	trailers := core.BlockTrailers{Blocks: []core.Digest{testDigest}}
	pin := core.Commit{Repository: "acme/gitops", SHA: pinSHA}
	mirrored := func() int {
		return queryInt(t, st, "SELECT count(*) FROM blocks WHERE block_commit_sha = $1", pinSHA)
	}

	mustClaimAs(t, st, "a", d.ID)
	mustExec(t, st, expireLease, d.ID)
	if err := st.MarkBlocksMirrored(t.Context(), blogProd, trailers, pin, d.ID, "a"); !errors.Is(err, core.ErrLeaseLost) {
		t.Fatalf("MarkBlocksMirrored after the lease expired = %v, want ErrLeaseLost", err)
	}
	mustClaimAs(t, st, "b", d.ID)
	if err := st.MarkBlocksMirrored(t.Context(), blogProd, trailers, pin, d.ID, "a"); !errors.Is(err, core.ErrLeaseLost) {
		t.Fatalf("MarkBlocksMirrored by the previous holder = %v, want ErrLeaseLost", err)
	}
	if n := mirrored(); n != 0 {
		t.Fatalf("refused call mirrored %d blocks", n)
	}
	if err := st.MarkBlocksMirrored(t.Context(), blogProd, trailers, pin, d.ID, "b"); err != nil {
		t.Fatalf("MarkBlocksMirrored by the holder: %v", err)
	}
	if n := mirrored(); n != 1 {
		t.Fatalf("holder mirrored %d blocks, want 1", n)
	}
}

func TestSchemaRejectsInvalidBlocks(t *testing.T) {
	t.Parallel()

	const insert = "INSERT INTO blocks (app_id, digest, commit_sha, created_by, cleared_at, cleared_by, unblock_commit_sha) VALUES ($1, "
	tests := []struct {
		name       string
		sql        string
		constraint string
	}{
		{name: "no subject", sql: insert + "NULL, NULL, 'ops', NULL, NULL, NULL)", constraint: "blocks_subject_check"},
		{name: "bad digest", sql: insert + "'sha256:x', NULL, 'ops', NULL, NULL, NULL)", constraint: "blocks_digest_check"},
		{name: "bad commit", sql: insert + "NULL, 'main', 'ops', NULL, NULL, NULL)", constraint: "blocks_commit_sha_check"},
		{name: "blank creator", sql: insert + "NULL, '" + testSHA + "', ' ', NULL, NULL, NULL)", constraint: "blocks_created_by_check"},
		{name: "cleared without actor", sql: insert + "NULL, '" + testSHA + "', 'ops', now(), NULL, NULL)", constraint: "blocks_cleared_check"},
		{name: "unblocked while active", sql: insert + "NULL, '" + testSHA + "', 'ops', NULL, NULL, '" + testSHA + "')", constraint: "blocks_unblock_check"},
		{name: "second active digest", sql: insert + "'" + testDigest + "', NULL, 'ops', NULL, NULL, NULL); " + insert + "'" + testDigest + "', NULL, 'ops', NULL, NULL, NULL)", constraint: "blocks_active_digest_key"},
		{name: "second active commit-only", sql: insert + "NULL, '" + testSHA + "', 'ops', NULL, NULL, NULL); " + insert + "NULL, '" + testSHA + "', 'ops', NULL, NULL, NULL)", constraint: "blocks_active_commit_key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			appID, err := st.EnsureApp(t.Context(), blogProd)
			if err != nil {
				t.Fatalf("EnsureApp: %v", err)
			}
			var lastErr error
			for statement := range strings.SplitSeq(tt.sql, "; ") {
				if lastErr = store.ExecSQL(t.Context(), st, statement, appID); lastErr != nil {
					break
				}
			}
			assertConstraint(t, lastErr, tt.constraint)
		})
	}

	st := storetest.Open(t)
	appID, err := st.EnsureApp(t.Context(), blogProd)
	if err != nil {
		t.Fatalf("EnsureApp: %v", err)
	}
	mustExec(t, st, insert+"'"+testDigest+"', NULL, 'ops', now(), 'ops', NULL)", appID)
	mustExec(t, st, insert+"'"+testDigest+"', NULL, 'ops', NULL, NULL, NULL)", appID)
}

func TestLastSuccessfulDeploymentSkipsBlockedDigests(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	succeed := func(digest core.Digest) core.Deployment {
		t.Helper()
		d := mustAdvance(t, st, mustCreate(t, st, deploymentOf("blog", randomSHA(t)), 0), core.StateVerifying)
		got, err := st.TransitionDeployment(t.Context(), store.Transition{
			ID: d.ID, From: core.StateVerifying, To: core.StateSucceeded, Lineage: core.Lineage{Digest: digest},
		})
		if err != nil {
			t.Fatalf("succeed %d: %v", d.ID, err)
		}
		return got
	}
	v1 := succeed(testDigest)
	v2 := succeed(otherDigest)
	v3 := succeed(thirdDigest)

	mustBlock(t, st, newBlock(thirdDigest, ""))
	got, err := st.LastSuccessfulDeployment(t.Context(), blogProd, store.SuccessFilter{})
	if err != nil || got.ID != v2.ID {
		t.Fatalf("LastSuccessfulDeployment = %d, %v, want %d (v3 is blocked)", got.ID, err, v2.ID)
	}
	got, err = st.LastSuccessfulDeployment(t.Context(), blogProd, store.SuccessFilter{Exclude: core.Version{Digest: otherDigest}})
	if err != nil || got.ID != v1.ID {
		t.Fatalf("LastSuccessfulDeployment(exclude v2) = %d, %v, want %d", got.ID, err, v1.ID)
	}

	mustBlock(t, st, newBlock("", v1.Commit.SHA))
	if got, err := st.LastSuccessfulDeployment(t.Context(), blogProd, store.SuccessFilter{Exclude: core.Version{Digest: otherDigest}}); err != nil || got.ID != v1.ID {
		t.Fatalf("a commit-only block does not hide a digest: got %d, %v, want %d", got.ID, err, v1.ID)
	}
	byCommit := store.SuccessFilter{Exclude: core.Version{Digest: otherDigest}, CommitBlocks: true}
	if _, err := st.LastSuccessfulDeployment(t.Context(), blogProd, byCommit); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("with commit blocks, the commit-blocked v1 is not a target: error = %v, want ErrNotFound", err)
	}

	if _, err := st.ClearBlocks(t.Context(), blogProd, core.BlockRef{Digest: thirdDigest}, "user:bob"); err != nil {
		t.Fatalf("ClearBlocks: %v", err)
	}
	if got, err := st.LastSuccessfulDeployment(t.Context(), blogProd, store.SuccessFilter{}); err != nil || got.ID != v3.ID {
		t.Fatalf("after unblock = %d, %v, want %d", got.ID, err, v3.ID)
	}
}

func TestCurrentDeployment(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(t *testing.T, st *store.Store) core.DeploymentID
	}{
		{
			name:  "nothing deployed",
			setup: func(*testing.T, *store.Store) core.DeploymentID { return 0 },
		},
		{
			name: "only queued, superseded and unpinned failures",
			setup: func(t *testing.T, st *store.Store) core.DeploymentID {
				t.Helper()
				mustCreate(t, st, deploymentOf("blog", randomSHA(t)), 0)
				mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateFailed)
				mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateCancelled)
				return 0
			},
		},
		{
			name: "latest success",
			setup: func(t *testing.T, st *store.Store) core.DeploymentID {
				t.Helper()
				mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateSucceeded)
				want := mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateSucceeded)
				mustCreate(t, st, deploymentOf("blog", randomSHA(t)), 0)
				mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateFailed)
				return want.ID
			},
		},
		{
			name: "in flight beats an earlier success",
			setup: func(t *testing.T, st *store.Store) core.DeploymentID {
				t.Helper()
				mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateSucceeded)
				return mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateSyncing).ID
			},
		},
		{
			name: "pinned failure",
			setup: func(t *testing.T, st *store.Store) core.DeploymentID {
				t.Helper()
				mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateSucceeded)
				failed := mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateFailed)
				mustExec(t, st, "UPDATE deployments SET pin_commit_sha = $2 WHERE id = $1", failed.ID, pinSHA)
				mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateFailed)
				return failed.ID
			},
		},
		{
			name: "pinned cancellation",
			setup: func(t *testing.T, st *store.Store) core.DeploymentID {
				t.Helper()
				cancelled := mustAdvance(t, st, mustCreate(t, st, deploymentOf("blog", randomSHA(t)), 0), core.StateSyncing)
				mustExec(t, st, "UPDATE deployments SET pin_commit_sha = $2 WHERE id = $1", cancelled.ID, pinSHA)
				_, err := st.TransitionDeployment(t.Context(), store.Transition{ID: cancelled.ID, From: core.StateSyncing, To: core.StateCancelled})
				if err != nil {
					t.Fatalf("cancel: %v", err)
				}
				return cancelled.ID
			},
		},
		{
			name: "started order beats creation order",
			setup: func(t *testing.T, st *store.Store) core.DeploymentID {
				t.Helper()
				older := mustCreate(t, st, deploymentOf("blog", randomSHA(t)), 0)
				newer := mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateSucceeded)
				older = mustAdvance(t, st, older, core.StateSucceeded)
				if !older.StartedAt.After(*newer.StartedAt) {
					t.Fatalf("fixture: %d started %v, %d started %v", older.ID, older.StartedAt, newer.ID, newer.StartedAt)
				}
				return older.ID
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st := storetest.Open(t)
			want := tt.setup(t, st)
			staging := deploymentOf("blog", randomSHA(t))
			staging.Target.Environment = "staging"
			mustCreateIn(t, st, staging, core.StateSucceeded)

			got, err := st.CurrentDeployment(t.Context(), blogProd)
			if want == 0 {
				if !errors.Is(err, core.ErrNotFound) {
					t.Fatalf("CurrentDeployment = %d, %v, want ErrNotFound", got.ID, err)
				}
				return
			}
			if err != nil || got.ID != want {
				t.Fatalf("CurrentDeployment = %d, %v, want %d", got.ID, err, want)
			}
		})
	}

	st := storetest.Open(t)
	if _, err := st.CurrentDeployment(t.Context(), core.Target{App: "blog"}); err == nil {
		t.Error("CurrentDeployment(invalid target) succeeded")
	}
}

func TestCurrentAndLatestDeployments(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	ids := func(t *testing.T, got []core.Deployment, err error) map[core.Target]core.DeploymentID {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		out := map[core.Target]core.DeploymentID{}
		for _, d := range got {
			if _, dup := out[d.Target]; dup {
				t.Errorf("%s listed twice", d.Target)
			}
			out[d.Target] = d.ID
		}
		return out
	}
	current, err := st.CurrentDeployments(t.Context())
	if got := ids(t, current, err); len(got) != 0 {
		t.Errorf("CurrentDeployments on an empty store = %v", got)
	}

	blogLive := mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateSucceeded)
	blogQueued := mustCreate(t, st, deploymentOf("blog", randomSHA(t)), 0)
	shopFailed := mustCreateIn(t, st, deploymentOf("shop", randomSHA(t)), core.StateFailed)
	staging := deploymentOf("blog", randomSHA(t))
	staging.Target.Environment = "staging"
	stagingSyncing := mustCreateIn(t, st, staging, core.StateSyncing)
	shopProd := core.Target{App: "shop", Environment: "prod"}

	current, err = st.CurrentDeployments(t.Context())
	wantCurrent := map[core.Target]core.DeploymentID{blogProd: blogLive.ID, stagingSyncing.Target: stagingSyncing.ID}
	if got := ids(t, current, err); !maps.Equal(got, wantCurrent) {
		t.Errorf("CurrentDeployments = %v, want %v", got, wantCurrent)
	}
	for _, d := range current {
		single, err := st.CurrentDeployment(t.Context(), d.Target)
		if err != nil || !reflect.DeepEqual(single, d) {
			t.Errorf("CurrentDeployment(%s) = %+v, %v; want %+v", d.Target, single, err, d)
		}
	}

	latest, err := st.LatestDeployments(t.Context())
	wantLatest := map[core.Target]core.DeploymentID{blogProd: blogQueued.ID, shopProd: shopFailed.ID, stagingSyncing.Target: stagingSyncing.ID}
	if got := ids(t, latest, err); !maps.Equal(got, wantLatest) {
		t.Errorf("LatestDeployments = %v, want %v", got, wantLatest)
	}
}

func TestCountFailedByTargetSince(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateSucceeded)
	mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateFailed)
	mustCreateIn(t, st, deploymentOf("blog", randomSHA(t)), core.StateFailed)
	staging := deploymentOf("blog", randomSHA(t))
	staging.Target.Environment = "staging"
	mustCreateIn(t, st, staging, core.StateFailed)
	old := mustCreateIn(t, st, deploymentOf("shop", randomSHA(t)), core.StateFailed)
	mustCreateIn(t, st, deploymentOf("wiki", randomSHA(t)), core.StateFailed)
	mustCreate(t, st, deploymentOf("mail", randomSHA(t)), 0)
	now := dbNow(t, st)
	mustExec(t, st, "UPDATE deployments SET finished_at = $2 WHERE id = $1", old.ID, now.Add(-25*time.Hour))

	want := map[core.Target]int{
		core.AppTarget("blog"): 2,
		staging.Target:         1,
		core.AppTarget("wiki"): 1,
	}
	got, err := st.CountFailedByTargetSince(t.Context(), now.Add(-24*time.Hour))
	if err != nil || !maps.Equal(got, want) {
		t.Errorf("CountFailedByTargetSince = %v, %v; want %v", got, err, want)
	}
	if got, err := st.CountFailedByTargetSince(t.Context(), now.Add(time.Hour)); err != nil || len(got) != 0 {
		t.Errorf("CountFailedByTargetSince(future) = %v, %v; want empty", got, err)
	}
}

func TestLockTarget(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	err := st.InTx(t.Context(), func(tx *store.Store) error {
		return tx.LockTarget(t.Context(), blogProd)
	})
	if err != nil || countApps(t, st, "blog") != 1 {
		t.Fatalf("LockTarget = %v, apps = %d", err, countApps(t, st, "blog"))
	}
	if err := st.LockTarget(t.Context(), core.Target{}); err == nil {
		t.Error("LockTarget(invalid target) succeeded")
	}
}

func TestCountFailedByTargetSinceUsesTheFailedFinishedIndex(t *testing.T) {
	t.Parallel()

	if plan := queryPlan(t, store.CountFailedByTargetSinceSQL, time.Now()); !strings.Contains(plan, "deployments_failed_finished_idx") {
		t.Errorf("plan does not use deployments_failed_finished_idx:\n%s", plan)
	}
}

func TestBlocksRetireOnceANewerAutomaticDeploySucceeds(t *testing.T) {
	t.Parallel()

	st := storetest.Open(t)
	deploy := func(source core.Source, env string, to core.State) core.Deployment {
		t.Helper()
		d := deploymentOf("blog", randomSHA(t))
		d.Source, d.Target.Environment = source, env
		return mustCreateIn(t, st, d, to)
	}
	listed := func() core.Block {
		t.Helper()
		blocks, err := st.ListBlocks(t.Context(), blogProd, false)
		if err != nil || len(blocks) != 1 {
			t.Fatalf("ListBlocks = %+v, %v, want one block", blocks, err)
		}
		return blocks[0]
	}
	wantHolding := func(why string) {
		t.Helper()
		if b := listed(); b.Retired() || b.RetiredAt != nil || b.RetiredByNumber != 0 {
			t.Errorf("%s: block retired at %v by #%d, want it holding", why, b.RetiredAt, b.RetiredByNumber)
		}
		if n, err := st.CountActiveBlocks(t.Context()); err != nil || n != 1 {
			t.Errorf("%s: CountActiveBlocks = %d, %v, want 1", why, n, err)
		}
	}

	queuedBefore := deploy(core.SourceWebhook, "prod", core.StateQueued)
	block := mustBlock(t, st, newBlock(testDigest, ""))
	mustAdvance(t, st, queuedBefore, core.StateSucceeded)
	wantHolding("a deploy queued before the block")
	deploy(core.SourceAPI, "prod", core.StateSucceeded)
	deploy(core.SourceCLI, "prod", core.StateSucceeded)
	wantHolding("manual deploys")
	deploy(core.SourceWebhook, "prod", core.StateFailed)
	wantHolding("a failed automatic deploy")
	deploy(core.SourcePoll, "staging", core.StateSucceeded)
	wantHolding("a deploy of another environment")

	retiring := deploy(core.SourcePoll, "prod", core.StateSucceeded)
	deploy(core.SourceWebhook, "prod", core.StateSucceeded)
	b := listed()
	if !b.Retired() || b.RetiredByNumber != retiring.Number || b.RetiredAt == nil {
		t.Fatalf("block = retired %v at %v by #%d, want retired by #%d", b.Retired(), b.RetiredAt, b.RetiredByNumber, retiring.Number)
	}
	if n, err := st.CountActiveBlocks(t.Context()); err != nil || n != 0 {
		t.Errorf("CountActiveBlocks = %d, %v, want 0 once retired", n, err)
	}
	if _, found, err := st.ActiveBlock(t.Context(), blogProd, core.BlockRef{Digest: testDigest}); err != nil || !found {
		t.Errorf("ActiveBlock of a retired block = %v, %v, want it still enforced", found, err)
	}

	holding := mustBlock(t, st, newBlock(otherDigest, ""))
	page, err := st.ListActiveBlocks(t.Context(), 10)
	if err != nil || !slices.Equal(blockIDs(page.Items), []core.BlockID{holding.ID, block.ID}) || page.Total != 2 || page.Retired != 1 {
		t.Errorf("ListActiveBlocks = %v of %d (%d retired), %v, want the holding block first, 1 of 2 retired", blockIDs(page.Items), page.Total, page.Retired, err)
	}
	if capped, err := st.ListActiveBlocks(t.Context(), 1); err != nil || !slices.Equal(blockIDs(capped.Items), []core.BlockID{holding.ID}) || capped.Retired != 1 {
		t.Errorf("ListActiveBlocks(1) = %v (%d retired), %v, want the holding block", blockIDs(capped.Items), capped.Retired, err)
	}
	if _, err := st.ClearBlocks(t.Context(), blogProd, core.BlockRef{Digest: otherDigest}, "user:bob"); err != nil {
		t.Fatalf("ClearBlocks: %v", err)
	}

	c := mustTrack(t, st, newTrackedCommit("blog", shaOf('b')))
	held := &core.BlockedError{Block: block}
	if _, ok, err := st.SettleTrackedCommit(t.Context(), c.ID, evaluation(core.ChecksSuccess, evaluatedAt), func(*store.Store) (core.DeploymentID, error) {
		return 0, fmt.Errorf("refused: %w", held)
	}); err != nil || ok {
		t.Fatalf("SettleTrackedCommit = %v, %v, want held", ok, err)
	}
	wantHolding("holding a commit again")
	deploy(core.SourceWebhook, "prod", core.StateSucceeded)
	if b := listed(); !b.Retired() {
		t.Error("block not retired by an automatic deploy queued after the hold")
	}

	if _, err := st.ClearBlocks(t.Context(), blogProd, core.BlockRef{Digest: testDigest}, "user:bob"); err != nil {
		t.Fatalf("ClearBlocks: %v", err)
	}
	all, err := st.ListBlocks(t.Context(), blogProd, true)
	if err != nil || len(all) != 2 || all[0].Retired() || all[0].RetiredAt != nil || all[1].Retired() {
		t.Errorf("cleared blocks = %+v, %v, want neither retired", all, err)
	}
}
