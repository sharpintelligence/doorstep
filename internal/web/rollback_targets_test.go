package web

import (
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

func TestAppRollbackTargetsFollowThePinnedSourceRef(t *testing.T) {
	t.Parallel()

	shaOld, shaBad := strings.Repeat("c", 40), strings.Repeat("d", 40)
	current := deployment(30, core.StateSucceeded)
	current.Digest = digestA
	sameImage := deployment(29, core.StateSucceeded)
	sameImage.Digest, sameImage.Commit.SHA = digestA, shaOld
	blockedCommit := deployment(28, core.StateSucceeded)
	blockedCommit.Digest, blockedCommit.Commit.SHA = digestB, shaBad
	for _, tt := range []struct {
		name string
		pins bool
		want string
	}{
		{name: "pinned offers the same image at another commit and refuses the blocked commit", pins: true, want: "rollback_to=29#"},
		{name: "unpinned ignores a commit block and refuses the same image", want: "rollback_to=28#"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakes()
			f.rollbacks.pins = tt.pins
			f.history.current = &current
			f.history.pages[0] = store.DeploymentPage{Items: []core.Deployment{current, sameImage, blockedCommit}}
			f.rollbacks.blocks = []core.Block{{ID: 1, Target: blog, Commit: core.Commit{SHA: shaBad}, Reason: "bad", CreatedBy: "user:oidc:bob", CreatedAt: testNow}}
			html := pageAs(t, f, "/apps/blog", deployer)
			history := between(t, html, `<section aria-labelledby="history-heading">`, `</section>`)
			if n := strings.Count(history, "Roll back to this"); n != 1 {
				t.Errorf("history offers %d rollbacks, want 1:\n%s", n, history)
			}
			if !strings.Contains(history, tt.want) {
				t.Errorf("history lacks %q", tt.want)
			}
		})
	}
}
