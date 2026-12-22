package web

import (
	"context"
	"time"

	"github.com/sharpintelligence/doorstep/internal/auth"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deploys"
	"github.com/sharpintelligence/doorstep/internal/locks"
	"github.com/sharpintelligence/doorstep/internal/promote"
	"github.com/sharpintelligence/doorstep/internal/rollback"
	"github.com/sharpintelligence/doorstep/internal/store"
)

type History interface {
	ListDeployments(ctx context.Context, f store.DeploymentFilter) (store.DeploymentPage, error)
	GetDeploymentHistory(ctx context.Context, id core.DeploymentID) (store.DeploymentHistory, error)
	GetDeployment(ctx context.Context, id core.DeploymentID) (core.Deployment, error)
	GetDeploymentByNumber(ctx context.Context, t core.Target, number core.DeploymentNumber) (core.Deployment, error)
	CurrentDeployment(ctx context.Context, t core.Target) (core.Deployment, error)
	CurrentDeployments(ctx context.Context) ([]core.Deployment, error)
	LatestDeployments(ctx context.Context) ([]core.Deployment, error)
	ListGateResultsFor(ctx context.Context, ids []core.DeploymentID) (map[core.DeploymentID][]core.GateResult, error)
	CountFailedByTargetSince(ctx context.Context, since time.Time) (map[core.Target]int, error)
}

type Queue interface {
	Entries(ctx context.Context, app string) ([]core.QueueEntry, error)
	AppEntries(ctx context.Context, app string) ([]core.QueueEntry, error)
	DeploymentWait(ctx context.Context, d core.Deployment) *core.QueueWait
}

type Locks interface {
	Lock(ctx context.Context, req locks.Request) (core.Lock, error)
	Unlock(ctx context.Context, target *core.Target, actor core.Actor, role core.Role) (core.Lock, error)
	List(ctx context.Context) ([]core.Lock, error)
}

type LockEvents interface {
	ListLockEvents(ctx context.Context, limit int) ([]core.LockEvent, error)
}

type Rollbacks interface {
	Rollback(ctx context.Context, req rollback.Request) (rollback.Result, error)
	Eligible(current *core.Deployment, to core.Deployment, blocks []core.Block) bool
}

type Blocks interface {
	ListBlocks(ctx context.Context, t core.Target) ([]core.Block, error)
	Block(ctx context.Context, req rollback.BlockRequest) (core.Block, bool, error)
	Unblock(ctx context.Context, t core.Target, ref core.BlockRef, actor core.Actor, role core.Role) ([]core.Block, error)
}

type BlockList interface {
	ListActiveBlocks(ctx context.Context, limit int) (store.ActiveBlocks, error)
	CountActiveBlocks(ctx context.Context) (int, error)
}

type Deploys interface {
	Deploy(ctx context.Context, req deploys.Request) (deploys.Result, error)
	Cancel(ctx context.Context, req deploys.CancelRequest) (core.Deployment, error)
}

type Audit interface {
	ListAudit(ctx context.Context, f store.AuditFilter) ([]core.AuditEntry, error)
}

type Tokens interface {
	Create(ctx context.Context, in auth.CreateTokenInput) (string, store.APIToken, error)
	List(ctx context.Context) ([]store.APIToken, error)
	Revoke(ctx context.Context, name string, by auth.Requester) error
	Configured(ctx context.Context) []auth.ConfiguredTokenStatus
}

type Promotions interface {
	Pending(ctx context.Context, t core.Target) (promote.Pending, error)
	MergedPullRequest(ctx context.Context, d core.Deployment) (promote.PullRequest, bool, error)
}
