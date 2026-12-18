package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type PromoteAfter struct {
	Apps    []core.Target
	Timeout time.Duration
}

type After func(core.Target) PromoteAfter

type Holds struct {
	Shared Shared
	After  After
}

const (
	nodeTracked    = "tracked"
	nodeDeployment = "deployment"
)

const promotionOrderSQL = `
WITH RECURSIVE subject AS (
    SELECT commit_sha, created_at, source IN ('webhook', 'poll') AS automatic FROM deployments WHERE id = $1
),
named AS (
    SELECT a.id, a.name
    FROM apps a
    JOIN unnest($2::text[], $3::text[]) AS n (name, environment)
        ON a.name = n.name AND a.environment = n.environment
),
node (app, kind, id, decides) AS (
    SELECT n.name, 'tracked'::text, t.id, true
    FROM tracked_commits t
    JOIN named n ON n.id = t.app_id
    JOIN subject s ON s.commit_sha = t.commit_sha
    UNION
    SELECT n.name, 'deployment'::text, d.id, true
    FROM deployments d
    JOIN named n ON n.id = d.app_id
    JOIN subject s ON s.commit_sha = d.commit_sha
    WHERE d.kind = 'deploy'
    UNION
    SELECT n.name, 'tracked'::text, t.id, false
    FROM tracked_commits t
    JOIN named n ON n.id = t.app_id
    JOIN subject s ON s.automatic AND t.commit_sha <> s.commit_sha AND t.created_at < s.created_at
    WHERE t.enqueued_at IS NULL AND t.superseded_by_id IS NULL AND t.skipped_at IS NULL
    UNION
    SELECT n.name, 'deployment'::text, d.id, false
    FROM deployments d
    JOIN named n ON n.id = d.app_id
    JOIN subject s ON s.automatic AND d.commit_sha <> s.commit_sha AND d.created_at < s.created_at
    WHERE d.kind = 'deploy' AND d.state = ANY($4::text[])
    UNION
    SELECT node.app, next.kind, next.id, true
    FROM node
    CROSS JOIN LATERAL (
        SELECT 'tracked'::text, t.superseded_by_id FROM tracked_commits t WHERE node.kind = 'tracked' AND t.id = node.id
        UNION ALL
        SELECT 'deployment'::text, t.deployment_id FROM tracked_commits t WHERE node.kind = 'tracked' AND t.id = node.id
        UNION ALL
        SELECT 'deployment'::text, d.superseded_by_id FROM deployments d WHERE node.kind = 'deployment' AND d.id = node.id AND d.state = 'superseded'
    ) AS next (kind, id)
    WHERE node.decides AND next.id IS NOT NULL
)
SELECT node.app, node.kind, node.id, node.decides, coalesce(d.number, 0), coalesce(d.state, ''), d.finished_at,
    coalesce(d.commit_sha, t.commit_sha),
    coalesce(t.enqueued_at IS NULL AND t.superseded_by_id IS NULL AND t.skipped_at IS NULL, false),
    now()
FROM node
LEFT JOIN tracked_commits t ON node.kind = 'tracked' AND t.id = node.id
LEFT JOIN deployments d ON node.kind = 'deployment' AND d.id = node.id
ORDER BY node.app, node.kind, node.id`

type orderNode struct {
	app      string
	kind     string
	id       int64
	decides  bool
	number   core.DeploymentNumber
	state    core.State
	finished *time.Time
	commit   string
	open     bool
}

func (s *Store) PromotionOrder(ctx context.Context, d core.Deployment, after PromoteAfter) (core.PromotionOrder, error) {
	if d.Kind != core.KindDeploy || len(after.Apps) == 0 {
		return core.PromotionOrder{}, nil
	}
	names := make([]string, 0, len(after.Apps))
	environments := make([]string, 0, len(after.Apps))
	for _, t := range after.Apps {
		names = append(names, t.App)
		environments = append(environments, t.Environment)
	}
	rows, err := s.db.Query(ctx, promotionOrderSQL, d.ID, names, environments, core.ClaimableStates())
	if err != nil {
		return core.PromotionOrder{}, fmt.Errorf("read the promotions deployment %d waits for: %w", d.ID, err)
	}
	var now time.Time
	nodes, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (orderNode, error) {
		var n orderNode
		err := row.Scan(&n.app, &n.kind, &n.id, &n.decides, &n.number, &n.state, &n.finished, &n.commit, &n.open, &now)
		return n, err
	})
	if err != nil {
		return core.PromotionOrder{}, fmt.Errorf("read the promotions deployment %d waits for: %w", d.ID, err)
	}
	byApp := map[string][]orderNode{}
	for _, n := range nodes {
		byApp[n.app] = append(byApp[n.app], n)
	}
	var wait *core.QueueWait
	for _, t := range after.Apps {
		order := orderAfter(d, t.App, byApp[t.App], after.Timeout, now)
		if order.Refusal != "" {
			return order, nil
		}
		if wait == nil {
			wait = order.Wait
		}
	}
	return core.PromotionOrder{Wait: wait}, nil
}

func orderAfter(d core.Deployment, app string, nodes []orderNode, timeout time.Duration, now time.Time) core.PromotionOrder {
	deadline := d.CreatedAt.Add(timeout)
	var running, pending, last *orderNode
	for i := range nodes {
		n := &nodes[i]
		switch {
		case requested(d) && n.commit != d.Commit.SHA:
		case !n.decides && n.kind == nodeTracked && !now.Before(deadline):
		case n.kind == nodeTracked:
			if n.open && pending == nil {
				pending = n
			}
		case n.state == core.StateQueued || n.state.Active():
			if running == nil {
				running = n
			}
		case !n.decides || n.state == core.StateSuperseded || n.finished == nil:
		case requested(d) && n.finished.Before(d.CreatedAt):
		case last == nil || n.finished.After(*last.finished):
			last = n
		}
	}
	switch {
	case running != nil:
		return core.PromotionOrder{Wait: &core.QueueWait{
			Reason:           core.WaitPromoteAfter,
			App:              app,
			DeploymentID:     core.DeploymentID(running.id),
			DeploymentNumber: running.number,
			CommitSHA:        running.commit,
		}}
	case pending != nil:
		if !now.Before(deadline) {
			return core.PromotionOrder{Refusal: fmt.Sprintf("%s did not queue its promotion of %s within %s (promote.after)", app, core.ShortSHA(pending.commit), timeout)}
		}
		return core.PromotionOrder{Wait: &core.QueueWait{
			Reason:    core.WaitPromoteAfter,
			App:       app,
			CommitSHA: pending.commit,
			TimeoutAt: &deadline,
		}}
	case last != nil && (last.state == core.StateFailed || last.state == core.StateCancelled):
		return core.PromotionOrder{Refusal: fmt.Sprintf("%s deployment %s of %s %s, so this promotion did not start (promote.after)", app, last.number.Ref(), core.ShortSHA(last.commit), last.state)}
	}
	return core.PromotionOrder{}
}

func requested(d core.Deployment) bool {
	return d.Source != core.SourceWebhook && d.Source != core.SourcePoll
}

func (s *Store) holdForPromotionOrder(ctx context.Context, d core.Deployment, after After) error {
	if after == nil || d.State != core.StateQueued {
		return nil
	}
	order, err := s.PromotionOrder(ctx, d, after(d.Target))
	if err != nil {
		return err
	}
	if order.Wait != nil {
		return &claimRejectedError{reason: SkipAfter}
	}
	return nil
}
