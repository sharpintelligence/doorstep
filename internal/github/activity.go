package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
)

const MaxBranchUpdates = 100

type BranchUpdateType string

const (
	BranchPushed      BranchUpdateType = "push"
	BranchForcePushed BranchUpdateType = "force_push"
	BranchCreated     BranchUpdateType = "branch_creation"
)

// BranchUpdate is one change of a branch's head. ActorID is the account GitHub authenticated for it, which no commit field can influence.
type BranchUpdate struct {
	Type    BranchUpdateType
	Before  string
	After   string
	ActorID int64
}

// BranchUpdates lists the newest changes of a branch's head, newest first, at most MaxBranchUpdates.
func (c *Client) BranchUpdates(ctx context.Context, owner, repo, branch string) ([]BranchUpdate, error) {
	if err := validateRef(branch); err != nil {
		return nil, err
	}
	path, err := repoPath(owner, repo, "activity")
	if err != nil {
		return nil, err
	}
	query := url.Values{"ref": {"refs/heads/" + branch}, "direction": {"desc"}, "per_page": {strconv.Itoa(MaxBranchUpdates)}}
	var out []struct {
		Type   BranchUpdateType `json:"activity_type"`
		Before string           `json:"before"`
		After  string           `json:"after"`
		Ref    string           `json:"ref"`
		Actor  accountResponse  `json:"actor"`
	}
	if err := c.Do(ctx, http.MethodGet, path+"?"+query.Encode(), nil, &out); err != nil {
		return nil, fmt.Errorf("list updates of branch %s in %s/%s: %w", branch, owner, repo, err)
	}
	updates := make([]BranchUpdate, 0, len(out))
	for _, u := range out {
		if u.Ref != "refs/heads/"+branch {
			return nil, fmt.Errorf("list updates of branch %s in %s/%s: response names ref %q", branch, owner, repo, u.Ref)
		}
		updates = append(updates, BranchUpdate{Type: u.Type, Before: u.Before, After: u.After, ActorID: u.Actor.ID})
	}
	return updates, nil
}
