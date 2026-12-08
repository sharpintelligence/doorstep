package core

import (
	"reflect"
	"slices"
	"testing"
)

func TestBlockTrailersWithin(t *testing.T) {
	t.Parallel()

	const (
		other = Digest("sha256:3333333333333333333333333333333333333333333333333333333333333333")
		third = Digest("sha256:5555555555555555555555555555555555555555555555555555555555555555")
		sha   = "4444444444444444444444444444444444444444"
	)
	commit := func(repository, sha string) Commit { return Commit{Repository: repository, SHA: sha} }
	pending := BlockTrailers{
		Blocks:           []Digest{testBlockDigest, other},
		Unblocks:         []Digest{other},
		BlockedCommits:   []Commit{commit("acme/blog", testBlockSHA), commit("acme/blog", sha)},
		UnblockedCommits: []Commit{commit("acme/blog", sha)},
	}
	tests := []struct {
		name    string
		pending BlockTrailers
		carried BlockTrailers
		want    BlockTrailers
	}{
		{name: "everything carried", pending: pending, carried: pending, want: pending},
		{
			name:    "partial overlap with commits matched by SHA only",
			pending: pending,
			carried: BlockTrailers{
				Blocks:         []Digest{other},
				Unblocks:       []Digest{testBlockDigest},
				BlockedCommits: []Commit{commit("acme/other", sha)},
			},
			want: BlockTrailers{Blocks: []Digest{other}, BlockedCommits: []Commit{commit("acme/blog", sha)}},
		},
		{name: "no overlap", pending: pending, carried: BlockTrailers{Blocks: []Digest{third}}},
		{name: "nothing carried", pending: pending},
		{name: "nothing pending", carried: pending},
		{name: "both empty"},
	}
	snapshot := func(b BlockTrailers) BlockTrailers {
		return BlockTrailers{
			Blocks:           slices.Clone(b.Blocks),
			Unblocks:         slices.Clone(b.Unblocks),
			BlockedCommits:   slices.Clone(b.BlockedCommits),
			UnblockedCommits: slices.Clone(b.UnblockedCommits),
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pendingBefore, carriedBefore := snapshot(tt.pending), snapshot(tt.carried)

			got := tt.pending.Within(tt.carried)
			if !slices.Equal(got.Blocks, tt.want.Blocks) || !slices.Equal(got.Unblocks, tt.want.Unblocks) ||
				!slices.Equal(got.BlockedCommits, tt.want.BlockedCommits) ||
				!slices.Equal(got.UnblockedCommits, tt.want.UnblockedCommits) {
				t.Errorf("Within() = %+v, want %+v", got, tt.want)
			}
			if !reflect.DeepEqual(tt.pending, pendingBefore) || !reflect.DeepEqual(tt.carried, carriedBefore) {
				t.Errorf("Within() changed its inputs: pending %+v, carried %+v", tt.pending, tt.carried)
			}
		})
	}
}
