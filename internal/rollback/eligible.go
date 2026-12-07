package rollback

import (
	"slices"

	"github.com/sharpintelligence/doorstep/internal/core"
)

// Eligible reports whether a rollback to the deployment would be accepted
// while current runs, by the same rules selectTarget and selectPromotedTarget
// apply. blocks are the target's blocks; cleared ones are ignored.
func Eligible(pinsSourceRef bool, current *core.Deployment, to core.Deployment, blocks []core.Block) bool {
	if to.State != core.StateSucceeded || (current != nil && (to.ID == current.ID || to.Target != current.Target)) {
		return false
	}
	promoted := to.Promoted()
	if current != nil {
		if current.Promoted() != promoted || sameVersion(pinsSourceRef, *current, to) {
			return false
		}
	}
	if !promoted && to.Digest == "" {
		return false
	}
	ref := blockRef(pinsSourceRef, to)
	return !slices.ContainsFunc(blocks, func(b core.Block) bool {
		return b.Active() && ((ref.Digest != "" && b.Digest == ref.Digest) || (ref.CommitSHA != "" && b.Commit.SHA == ref.CommitSHA))
	})
}

func (s *Service) Eligible(current *core.Deployment, to core.Deployment, blocks []core.Block) bool {
	return Eligible(s.pinsSourceRef(to.Target), current, to, blocks)
}

func blockRef(pinsSourceRef bool, to core.Deployment) core.BlockRef {
	if to.Promoted() {
		return core.BlockRef{CommitSHA: to.Commit.SHA}
	}
	ref := core.BlockRef{Digest: to.Digest}
	if pinsSourceRef {
		ref.CommitSHA = to.Commit.SHA
	}
	return ref
}

func sameVersion(pinsSourceRef bool, bad, to core.Deployment) bool {
	if bad.Promoted() {
		return to.SameVersion(bad)
	}
	return versionOf(pinsSourceRef, bad).Matches(to)
}

func versionOf(pinsSourceRef bool, d core.Deployment) core.Version {
	v := core.Version{Digest: d.Digest}
	if d.Digest != "" && pinsSourceRef {
		v.CommitSHA = d.Commit.SHA
	}
	return v
}
