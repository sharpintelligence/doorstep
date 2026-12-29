package engine

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type Claim struct {
	Deployment  core.Deployment
	Attempt     int
	Priority    core.Priority
	Superseded  []core.DeploymentID
	LeaseHolder string
}

type Result struct {
	RequeueAfter time.Duration
}

type Transition struct {
	ID             core.DeploymentID
	From           core.State
	To             core.State
	Actor          string
	Message        string
	Data           json.RawMessage
	FailureReason  string
	SupersededByID *core.DeploymentID
	Lineage        core.Lineage
	ExpectRetries  *int
	LeaseHolder    string
}

// PinRequest asks for a pin. PullRequest is the one whose merge was requested before, if any, and MergeRequested is called
// with the number of each before its merge is requested, which fails when it fails.
type PinRequest struct {
	PullRequest    int
	MergeRequested func(ctx context.Context, number int) error
	Deployment     core.Deployment
	Digest         core.Digest
	Blocks         []core.Digest
	Unblocks       []core.Digest
	Repin          bool
}

type PinResult struct {
	Commit   core.Commit
	Previous core.Digest
	Images   core.ImageSet
	Changed  bool
	Carried  core.BlockTrailers
}

type PromoteRequest struct {
	Deployment core.Deployment
	Since      time.Time
	Trailers   core.BlockTrailers
}

type ImagePin struct {
	Repository string
	Tag        string
	Digest     core.Digest
}

func (p ImagePin) String() string {
	if p.Tag == "" {
		return p.Repository + "@" + string(p.Digest) + " (unchanged)"
	}
	return p.Repository + "@" + string(p.Digest) + " (built from " + p.Tag[:min(len(p.Tag), 12)] + ")"
}

type Promoter interface {
	Pins(ctx context.Context, d core.Deployment) ([]ImagePin, error)
	ImageTimeout(t core.Target) time.Duration
	Content(ctx context.Context, d core.Deployment) (core.Content, error)
	Promote(ctx context.Context, req PromoteRequest) (PinResult, error)
	Head(ctx context.Context, d core.Deployment) (string, error)
}

type DeploymentStore interface {
	Get(ctx context.Context, id core.DeploymentID) (core.Deployment, error)
	Transition(ctx context.Context, t Transition) (core.Deployment, error)
	SetLineage(ctx context.Context, id core.DeploymentID, l core.Lineage, actor, leaseHolder string) (core.Deployment, error)
	TimeInState(ctx context.Context, id core.DeploymentID, state core.State) (time.Duration, error)
	RetryState(ctx context.Context, id core.DeploymentID) (RetryState, error)
	StagingRun(ctx context.Context, id core.DeploymentID) (core.StagingRun, error)
	ListGateResults(ctx context.Context, id core.DeploymentID) ([]core.GateResult, error)
	StagingLocations(ctx context.Context, finishedWithin time.Duration) ([]core.StagingLocation, error)
	PinPullRequest(ctx context.Context, id core.DeploymentID) (int, error)
	RecordStrayPin(ctx context.Context, id core.DeploymentID, message string) (bool, error)
	RecordNote(ctx context.Context, id core.DeploymentID, leaseHolder, message string, data json.RawMessage) error
}

type RetryState struct {
	Retries     int
	Delay       time.Duration
	MaxAttempts int
	Unreachable int
}

type DigestResolver interface {
	Resolve(ctx context.Context, ref core.ImageRef) (core.Digest, error)
}

type ImageResolver interface {
	Several(t core.Target) bool
	Resolve(ctx context.Context, d core.Deployment) (core.ImageSet, error)
	Timeout(t core.Target) time.Duration
}

type PinWriter interface {
	Pin(ctx context.Context, req PinRequest) (PinResult, error)
	Abandon(ctx context.Context, req PinRequest) error
	Current(ctx context.Context, d core.Deployment) (core.ImageSet, error)
	SourceRef(ctx context.Context, d core.Deployment, revision string) (string, bool, error)
}

type SyncRequest struct {
	Target   core.Target
	Revision string
	Digests  []core.Digest
	Since    time.Time
}

type SyncWatcher interface {
	WaitSynced(ctx context.Context, req SyncRequest, observe func(core.SyncStatus)) (core.SyncStatus, error)
	Check(ctx context.Context, req SyncRequest) (core.SyncStatus, error)
	Health(ctx context.Context, t core.Target) (core.Health, error)
}

type SharedApplications interface {
	FailedPins(ctx context.Context, t core.Target) ([]core.Deployment, error)
}

type PromotionOrder interface {
	PromotionOrder(ctx context.Context, d core.Deployment) (core.PromotionOrder, error)
}

type GateEvaluator interface {
	Evaluate(ctx context.Context, d core.Deployment, phase core.GatePhase, leaseHolder string) (core.GateOutcome, error)
	Reevaluate(ctx context.Context, d core.Deployment, phase core.GatePhase, leaseHolder string) (core.GateOutcome, error)
	EvaluateStaging(ctx context.Context, d core.Deployment, run core.StagingRun, leaseHolder string) (core.GateOutcome, error)
}

type BlockList interface {
	Blocked(ctx context.Context, t core.Target, commit core.Commit, digest core.Digest) (core.Block, bool, error)
	Holding(ctx context.Context, t core.Target, content core.Content) (core.Block, bool, error)
	MarkHeld(ctx context.Context, id core.BlockID) error
	PendingTrailers(ctx context.Context, t core.Target) (core.BlockTrailers, error)
	MarkMirrored(ctx context.Context, t core.Target, trailers core.BlockTrailers, commit core.Commit, id core.DeploymentID, leaseHolder string) error
}

type RollbackTrigger string

const (
	RollbackTriggerGateFailed RollbackTrigger = "gate_failed"
	RollbackTriggerSyncFailed RollbackTrigger = "sync_failed"
)

type RollbackOutcome string

const (
	RollbackQueued             RollbackOutcome = "queued"
	RollbackWithheldMigrations RollbackOutcome = "withheld_migrations"
	RollbackNoTarget           RollbackOutcome = "no_target"
	RollbackSameVersion        RollbackOutcome = "same_version"
	RollbackInProgress         RollbackOutcome = "rollback_in_progress"
)

type RollbackPlan struct {
	Outcome    RollbackOutcome
	Rollback   *core.Deployment
	To         *core.Deployment
	Migrations []core.Deployment
}

type AutoRollbackRequest struct {
	Deployment core.Deployment
	Trigger    RollbackTrigger
	Reason     string
	Fail       func(RollbackPlan) (Transition, error)
}

type AutoRollbackResult struct {
	Plan      RollbackPlan
	Failed    core.Deployment
	Cancelled []core.DeploymentID
}

type AutoRollbacker interface {
	Enabled(t core.Target) bool
	FailAndRollBack(ctx context.Context, req AutoRollbackRequest) (AutoRollbackResult, error)
}

type Skip struct {
	Baseline core.Deployment
	Reason   string
	Files    int
}

type ChangeChecker interface {
	NothingDeployable(ctx context.Context, d core.Deployment, log *slog.Logger) (Skip, bool)
}

type Notifier interface {
	Notify(ctx context.Context, n core.Notification)
}

type Metrics interface {
	DeploymentStarted(app string)
	DeploymentFinished(app string, outcome Outcome, duration time.Duration)
	DeploymentRetried(app string, class core.FailureClass)
	CommitSkipped(app string)
}

type Outcome string

const (
	OutcomeSucceeded      Outcome = "succeeded"
	OutcomeFailed         Outcome = "failed"
	OutcomeRolledBack     Outcome = "rolled_back"
	OutcomeRollbackFailed Outcome = "rollback_failed"
	OutcomeCancelled      Outcome = "cancelled"
	OutcomeSuperseded     Outcome = "superseded"
	OutcomeSkipped        Outcome = "skipped"
)

type nopNotifier struct{}

func (nopNotifier) Notify(context.Context, core.Notification) {}

type nopMetrics struct{}

func (nopMetrics) DeploymentStarted(string) {}

func (nopMetrics) DeploymentFinished(string, Outcome, time.Duration) {}

func (nopMetrics) DeploymentRetried(string, core.FailureClass) {}

func (nopMetrics) CommitSkipped(string) {}
