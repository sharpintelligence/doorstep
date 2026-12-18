package store_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

var ntfyProd = core.Target{App: "ntfy", Environment: "prod"}

func promotedOf(t *testing.T, st *store.Store, sha, version string, to core.State) core.Deployment {
	t.Helper()
	d := deploymentOf("ntfy", sha)
	d.Commit.Repository = "acme/homelab"
	d.Image = core.ImageRef{}
	created := mustCreate(t, st, d, 0)
	resolving := mustAdvance(t, st, created, core.StateResolving)
	pinning, err := st.TransitionDeployment(t.Context(), store.Transition{
		ID: resolving.ID, From: core.StateResolving, To: core.StatePinning, Actor: "worker",
		Lineage: core.Lineage{ContentVersion: version},
	})
	if err != nil {
		t.Fatalf("TransitionDeployment to pinning: %v", err)
	}
	syncing, err := st.TransitionDeployment(t.Context(), store.Transition{
		ID: pinning.ID, From: core.StatePinning, To: core.StateSyncing, Actor: "worker",
		Lineage: core.Lineage{GitOpsRepository: "acme/homelab", PinCommitSHA: randomSHA(t)},
	})
	if err != nil {
		t.Fatalf("TransitionDeployment to syncing: %v", err)
	}
	return mustAdvance(t, st, syncing, to)
}

func TestLastSuccessfulPromotion(t *testing.T) {
	t.Parallel()

	st, _ := openMigrated(t)
	v1, v2 := strings.Repeat("1", 64), strings.Repeat("2", 64)
	first := promotedOf(t, st, randomSHA(t), v1, core.StateSucceeded)
	if first.ContentVersion != v1 {
		t.Fatalf("content version = %q, want %q", first.ContentVersion, v1)
	}
	docs := promotedOf(t, st, randomSHA(t), v1, core.StateSucceeded)
	bad := promotedOf(t, st, randomSHA(t), v2, core.StateVerifying)

	got, err := st.LastSuccessfulPromotion(t.Context(), ntfyProd, core.Deployment{})
	if err != nil || got.ID != docs.ID {
		t.Fatalf("LastSuccessfulPromotion() = %d, %v; want the newest succeeded %d", got.ID, err, docs.ID)
	}
	if got, err := st.LastSuccessfulPromotion(t.Context(), ntfyProd, bad); err != nil || got.ID != docs.ID {
		t.Errorf("LastSuccessfulPromotion(excluding %s) = %d, %v; want %d", v2, got.ID, err, docs.ID)
	}
	if _, err := st.LastSuccessfulPromotion(t.Context(), ntfyProd, docs); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("LastSuccessfulPromotion(excluding %s) error = %v, want ErrNotFound: both succeeded deployments run it", v1, err)
	}
	unknown := core.Deployment{Commit: docs.Commit}
	if got, err := st.LastSuccessfulPromotion(t.Context(), ntfyProd, unknown); err != nil || got.ID != first.ID {
		t.Errorf("LastSuccessfulPromotion(excluding commit %s) = %d, %v; want %d", docs.Commit.SHA, got.ID, err, first.ID)
	}
	redeploy := core.Deployment{Commit: docs.Commit, ContentVersion: v2}
	if got, err := st.LastSuccessfulPromotion(t.Context(), ntfyProd, redeploy); err != nil || got.ID != first.ID {
		t.Errorf("LastSuccessfulPromotion(excluding commit %s with another version) = %d, %v; want %d", docs.Commit.SHA, got.ID, err, first.ID)
	}
	mustBlock(t, st, core.Block{Target: ntfyProd, Commit: docs.Commit, Reason: "broke ntfy", CreatedBy: "user:alice"})
	if got, err := st.LastSuccessfulPromotion(t.Context(), ntfyProd, core.Deployment{}); err != nil || got.ID != first.ID {
		t.Errorf("LastSuccessfulPromotion() with %s blocked = %d, %v; want %d", docs.Commit.SHA, got.ID, err, first.ID)
	}
	if _, err := st.LastSuccessfulDeployment(t.Context(), ntfyProd, store.SuccessFilter{}); !errors.Is(err, core.ErrNotFound) {
		t.Errorf("LastSuccessfulDeployment() error = %v, want ErrNotFound for promoted deployments", err)
	}
}

func TestContentBlocks(t *testing.T) {
	t.Parallel()

	st, databaseURL := openMigrated(t)
	bad := core.Commit{Repository: "acme/homelab", SHA: randomSHA(t)}
	files := []core.BlockFile{{Path: "kubernetes/apps/ntfy/Chart.yaml", Blob: strings.Repeat("a", 40)}, {Path: "kubernetes/apps/ntfy/old.yaml"}}
	block := mustBlock(t, st, core.Block{Target: ntfyProd, Commit: bad, Files: files, Reason: "broke ntfy", CreatedBy: "system:doorstep"})
	if !reflect.DeepEqual(block.Files, files) || block.Commit != bad {
		t.Fatalf("block = %+v, want the commit and files", block)
	}
	mustBlock(t, st, core.Block{Target: ntfyProd, Commit: core.Commit{Repository: "acme/homelab", SHA: randomSHA(t)}, Reason: "commit only", CreatedBy: "user:alice"})
	active, err := st.ActiveContentBlocks(t.Context(), ntfyProd)
	if err != nil || len(active) != 1 || active[0].ID != block.ID {
		t.Fatalf("ActiveContentBlocks() = %+v, %v; want only block %d", active, err, block.ID)
	}
	again, created, err := st.CreateBlock(t.Context(), core.Block{Target: ntfyProd, Commit: bad, Files: files, Reason: "again", CreatedBy: "user:bob"})
	if err != nil || created || again.ID != block.ID {
		t.Errorf("CreateBlock(again) = %d created %v, %v; want the existing block %d", again.ID, created, err, block.ID)
	}

	trailers, err := st.PendingBlockTrailers(t.Context(), ntfyProd)
	if err != nil || !reflect.DeepEqual(trailers.BlockedCommits, []core.Commit{bad}) || len(trailers.Blocks) != 0 || len(trailers.UnblockedCommits) != 0 {
		t.Fatalf("PendingBlockTrailers() = %+v, %v; want a block of %s", trailers, err, bad.SHA)
	}
	if err := st.MarkBlocksMirrored(t.Context(), ntfyProd, trailers, core.Commit{Repository: "acme/homelab", SHA: pinSHA}, 0, ""); err != nil {
		t.Fatalf("MarkBlocksMirrored: %v", err)
	}
	if trailers, err := st.PendingBlockTrailers(t.Context(), ntfyProd); err != nil || !trailers.IsZero() {
		t.Fatalf("PendingBlockTrailers() after mirroring = %+v, %v; want none", trailers, err)
	}
	if _, err := st.ClearBlocks(t.Context(), ntfyProd, core.BlockRef{CommitSHA: bad.SHA}, "user:alice"); err != nil {
		t.Fatalf("ClearBlocks: %v", err)
	}
	trailers, err = st.PendingBlockTrailers(t.Context(), ntfyProd)
	if err != nil || !reflect.DeepEqual(trailers.UnblockedCommits, []core.Commit{bad}) || len(trailers.BlockedCommits) != 0 {
		t.Fatalf("PendingBlockTrailers() after clearing = %+v, %v; want an unblock of %s", trailers, err, bad.SHA)
	}
	if err := st.MarkBlocksMirrored(t.Context(), ntfyProd, trailers, core.Commit{Repository: "acme/homelab", SHA: secondPinSHA}, 0, ""); err != nil {
		t.Fatalf("MarkBlocksMirrored unblock: %v", err)
	}
	blocks, err := st.ListBlocks(t.Context(), ntfyProd, true)
	if err != nil {
		t.Fatalf("ListBlocks: %v", err)
	}
	for _, b := range blocks {
		if b.ID == block.ID && (b.BlockCommitSHA != pinSHA || b.UnblockCommitSHA != secondPinSHA) {
			t.Errorf("block mirrors = %s / %s, want %s / %s", b.BlockCommitSHA, b.UnblockCommitSHA, pinSHA, secondPinSHA)
		}
	}

	conn := connectRaw(t, databaseURL)
	for name, sql := range map[string]string{
		"files with a digest": `UPDATE blocks SET digest = 'sha256:` + strings.Repeat("b", 64) + `' WHERE id = $1`,
		"empty files":         `UPDATE blocks SET files = '[]'::jsonb WHERE id = $1`,
		"files not a list":    `UPDATE blocks SET files = '{}'::jsonb WHERE id = $1`,
	} {
		if _, err := conn.Exec(t.Context(), sql, int64(block.ID)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	d := mustCreate(t, st, newDeployment("ntfy"), 0)
	if _, err := conn.Exec(t.Context(), `UPDATE deployments SET content_version = 'abc' WHERE id = $1`, int64(d.ID)); err == nil {
		t.Error("a malformed content version was accepted")
	}
}

func TestRestoredBlocksAndTheRestoreMarker(t *testing.T) {
	t.Parallel()

	st, _ := openMigrated(t)
	if done, err := st.BlocksRestored(t.Context(), ntfyProd); err != nil || done {
		t.Fatalf("BlocksRestored() = %v, %v; want false for a new app", done, err)
	}
	commit := core.Commit{Repository: "acme/homelab", SHA: randomSHA(t)}
	if known, err := st.CommitEverBlocked(t.Context(), ntfyProd, commit.SHA); err != nil || known {
		t.Fatalf("CommitEverBlocked() = %v, %v; want false", known, err)
	}
	restored := mustBlock(t, st, core.Block{
		Target: ntfyProd, Commit: commit, Reason: "restored", CreatedBy: "system:doorstep",
		Files: []core.BlockFile{{Path: "kubernetes/apps/ntfy/Chart.yaml"}}, BlockCommitSHA: pinSHA,
	})
	if restored.BlockCommitSHA != pinSHA {
		t.Errorf("restored block mirror = %q, want %s", restored.BlockCommitSHA, pinSHA)
	}
	if trailers, err := st.PendingBlockTrailers(t.Context(), ntfyProd); err != nil || !trailers.IsZero() {
		t.Errorf("PendingBlockTrailers() = %+v, %v; want none for a block already in git", trailers, err)
	}
	if _, err := st.ClearBlocks(t.Context(), ntfyProd, core.BlockRef{CommitSHA: commit.SHA}, "user:alice"); err != nil {
		t.Fatalf("ClearBlocks: %v", err)
	}
	if known, err := st.CommitEverBlocked(t.Context(), ntfyProd, commit.SHA); err != nil || !known {
		t.Errorf("CommitEverBlocked() after clearing = %v, %v; want true", known, err)
	}
	for range 2 {
		if err := st.MarkBlocksRestored(t.Context(), ntfyProd); err != nil {
			t.Fatalf("MarkBlocksRestored: %v", err)
		}
	}
	if done, err := st.BlocksRestored(t.Context(), ntfyProd); err != nil || !done {
		t.Errorf("BlocksRestored() = %v, %v; want true", done, err)
	}
	if done, _ := st.BlocksRestored(t.Context(), core.Target{App: "grafana", Environment: "prod"}); done {
		t.Error("BlocksRestored() of another app = true")
	}
}
