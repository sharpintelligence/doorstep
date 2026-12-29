package rollback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const (
	MaxAttempts           = 3
	cancelledByRollback   = "cancelled by rollback request"
	cancelledBlockedQueue = "cancelled by rollback request: commit is blocked"
)

type Observer interface {
	RollbackRequested(app string, trigger Trigger)
}

type Options struct {
	Repository    Repository
	Contents      Contents
	Observer      Observer
	PinsSourceRef func(core.Target) bool
	Images        func(core.Target) []string
	Logger        *slog.Logger
}

type Service struct {
	repo          Repository
	contents      Contents
	observer      Observer
	pinsSourceRef func(core.Target) bool
	images        func(core.Target) []string
	logger        *slog.Logger
}

type Request struct {
	Target           core.Target
	ToDeployment     *core.DeploymentID
	ToNumber         *core.DeploymentNumber
	ToDigest         core.Digest
	Reason           string
	ConfirmMigration bool
	Actor            core.Actor
	Role             core.Role
}

type Result struct {
	Rollback   core.Deployment
	RolledBack core.Deployment
	To         core.Deployment
	Block      *core.Block
	Cancelled  []core.Deployment
	Migrations []core.Deployment
}

type BlockRequest struct {
	Target core.Target
	Ref    core.BlockRef
	Reason string
	Actor  core.Actor
	Role   core.Role
}

func New(opts Options) (*Service, error) {
	if opts.Repository == nil {
		return nil, errors.New("rollback: repository is required")
	}
	s := &Service{repo: opts.Repository, contents: opts.Contents, observer: opts.Observer, pinsSourceRef: opts.PinsSourceRef, images: opts.Images, logger: opts.Logger}
	if s.observer == nil {
		s.observer = nopObserver{}
	}
	if s.pinsSourceRef == nil {
		s.pinsSourceRef = func(core.Target) bool { return false }
	}
	if s.images == nil {
		s.images = func(core.Target) []string { return nil }
	}
	if s.logger == nil {
		s.logger = slog.New(slog.DiscardHandler)
	}
	return s, nil
}

func (s *Service) Rollback(ctx context.Context, req Request) (Result, error) {
	req.Reason = strings.TrimSpace(req.Reason)
	if err := req.validate(); err != nil {
		return Result{}, err
	}
	var (
		result Result
		err    error
	)
	for range MaxAttempts {
		result, err = s.rollbackOnce(ctx, req)
		if !errors.Is(err, core.ErrStateConflict) {
			break
		}
	}
	if err != nil {
		return Result{}, fmt.Errorf("roll back %s: %w", req.Target, err)
	}
	attrs := []any{
		slog.String("app", req.Target.String()),
		slog.Int64("rollback_id", int64(result.Rollback.ID)),
		slog.Int64("rolled_back_id", int64(result.RolledBack.ID)),
		slog.Int64("to_id", int64(result.To.ID)),
		slog.String("digest", string(result.To.Digest)),
		slog.String("actor", req.Actor.String()),
	}
	if result.Block != nil {
		attrs = append(attrs, slog.String("blocked", result.Block.Subject()))
	}
	if len(result.Migrations) > 0 {
		attrs = append(attrs, slog.Any("migration_deployment_ids", deploymentIDs(result.Migrations)))
	}
	s.logger.InfoContext(ctx, "rollback requested", attrs...)
	s.observer.RollbackRequested(req.Target.App, TriggerManual)
	return result, nil
}

func (r Request) validate() error {
	errs := []error{r.Target.Validate(), r.Actor.Validate()}
	if r.named() > 1 {
		errs = append(errs, errors.New("name at most one of a deployment and a digest to roll back to"))
	}
	if r.ToDeployment != nil && *r.ToDeployment <= 0 {
		errs = append(errs, fmt.Errorf("deployment id %d must be positive", *r.ToDeployment))
	}
	if r.ToNumber != nil && *r.ToNumber <= 0 {
		errs = append(errs, fmt.Errorf("deployment number %d must be positive", *r.ToNumber))
	}
	if r.ToDigest != "" {
		errs = append(errs, r.ToDigest.Validate())
	}
	errs = append(errs, core.ValidateBlockReason(r.Reason))
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: %w", core.ErrInvalidRollback, err)
	}
	return nil
}

func (r Request) named() int {
	n := 0
	if r.ToDeployment != nil {
		n++
	}
	if r.ToNumber != nil {
		n++
	}
	if r.ToDigest != "" {
		n++
	}
	return n
}

func (r Request) namesDeployment() bool {
	return r.ToDeployment != nil || r.ToNumber != nil
}

func requestedDeployment(ctx context.Context, tx Repository, req Request) (core.Deployment, error) {
	var (
		d    core.Deployment
		err  error
		name string
	)
	if req.ToNumber != nil {
		name = req.ToNumber.Ref()
		d, err = tx.GetDeploymentByNumber(ctx, req.Target, *req.ToNumber)
	} else {
		name = "with id " + strconv.FormatInt(int64(*req.ToDeployment), 10)
		d, err = tx.GetDeployment(ctx, *req.ToDeployment)
	}
	if errors.Is(err, core.ErrNotFound) {
		known, rangeErr := numberRange(ctx, tx, req.Target)
		if rangeErr != nil {
			return core.Deployment{}, rangeErr
		}
		return core.Deployment{}, fmt.Errorf("%w: %s has no deployment %s; %s", core.ErrInvalidRollback, req.Target.App, name, known)
	}
	return d, err
}

func numberRange(ctx context.Context, tx Repository, t core.Target) (string, error) {
	page, err := tx.ListDeployments(ctx, store.DeploymentFilter{App: t.App, Environment: t.Environment, Limit: 1})
	if err != nil {
		return "", err
	}
	switch {
	case len(page.Items) == 0:
		return "it has no deployments yet", nil
	case page.Items[0].Number == 1:
		return "its only deployment is #1", nil
	default:
		return "its deployments are #1 to " + page.Items[0].Number.Ref(), nil
	}
}

func (s *Service) rollbackOnce(ctx context.Context, req Request) (Result, error) {
	prepared, err := s.prepareContent(ctx, req.Target, func(r Repository) (core.Deployment, core.Deployment, bool) {
		bad, err := r.CurrentDeployment(ctx, req.Target)
		if err != nil {
			return core.Deployment{}, core.Deployment{}, false
		}
		to, err := s.selectTarget(ctx, r, req, bad)
		return bad, to, err == nil
	})
	if err != nil {
		return Result{}, err
	}
	var result Result
	err = s.repo.InTx(ctx, func(tx Repository) error {
		if err := tx.LockTarget(ctx, req.Target); err != nil {
			return err
		}
		if err := openRollback(ctx, tx, req.Target); err != nil {
			return err
		}
		bad, err := tx.CurrentDeployment(ctx, req.Target)
		if errors.Is(err, core.ErrNotFound) {
			return fmt.Errorf("%w: nothing has been deployed to %s", core.ErrNoRollbackTarget, req.Target)
		}
		if err != nil {
			return err
		}
		to, err := s.selectTarget(ctx, tx, req, bad)
		if err != nil {
			return err
		}
		plan, err := s.planFor(prepared, bad, to)
		if err != nil {
			return err
		}
		crossed, err := tx.MigrationsBetween(ctx, req.Target, to, bad)
		if err != nil {
			return err
		}
		if len(crossed) > 0 && !req.ConfirmMigration {
			return &core.MigrationRollbackError{To: to, Migrations: crossed}
		}

		actor := req.Actor.String()
		reason := req.Reason
		if reason == "" {
			reason = "rolled back by " + actor
		}
		var cancelled []core.Deployment
		if !bad.State.Terminal() {
			stopped, err := tx.TransitionDeployment(ctx, store.Transition{
				ID: bad.ID, From: bad.State, To: core.StateCancelled, Actor: actor, Message: cancelledByRollback,
			})
			if err != nil {
				return err
			}
			cancelled = append(cancelled, stopped)
		}

		rb, _, err := tx.EnqueueDeployment(ctx, core.Deployment{
			Target:          req.Target,
			Kind:            core.KindRollback,
			Source:          core.SourceAPI,
			RequestedBy:     actor,
			Commit:          to.Commit,
			Change:          to.Change.Cleaned(),
			Image:           to.Image,
			Digest:          to.Digest,
			Images:          to.Images.Unpinned(),
			RollbackOfID:    &bad.ID,
			Migration:       len(crossed) > 0,
			MigrationReason: crossingReason(crossed),
		}, core.PriorityRollback)
		if err != nil {
			return err
		}
		recorded, replaced, err := blockReplaced(ctx, tx, blockFor(req.Target, reason, req.Actor, bad, to, plan), rb.ID)
		if err != nil {
			return err
		}
		cancelled = append(cancelled, replaced...)

		bad, err = tx.GetDeployment(ctx, bad.ID)
		if err != nil {
			return err
		}
		result = Result{Rollback: rb, RolledBack: bad, To: to, Block: recorded, Cancelled: cancelled, Migrations: crossed}
		entry, err := rollbackAudit(req, result)
		if err != nil {
			return err
		}
		return tx.RecordAudit(ctx, entry)
	})
	return result, err
}

func blockReplaced(ctx context.Context, tx Repository, block core.Block, rollbackID core.DeploymentID) (*core.Block, []core.Deployment, error) {
	var cancelled []core.Deployment
	if block.Commit.SHA != "" {
		queued, err := cancelQueuedDeploys(ctx, tx, block.Target, block.Commit.SHA, *block.DeploymentID, block.CreatedBy)
		if err != nil {
			return nil, nil, err
		}
		cancelled = queued
	}
	if block.Digest == "" && block.Commit.SHA == "" {
		return nil, cancelled, nil
	}
	block.RollbackID = &rollbackID
	recorded, _, err := tx.CreateBlock(ctx, block)
	if err != nil {
		return nil, nil, err
	}
	return &recorded, cancelled, nil
}

func openRollback(ctx context.Context, tx Repository, t core.Target) error {
	page, err := tx.ListDeployments(ctx, store.DeploymentFilter{
		App:         t.App,
		Environment: t.Environment,
		Kinds:       []core.Kind{core.KindRollback},
		States:      core.ClaimableStates(),
		Limit:       1,
	})
	if err != nil {
		return err
	}
	if len(page.Items) > 0 {
		return &core.RollbackInProgressError{Deployment: page.Items[0]}
	}
	return nil
}

func (s *Service) version(d core.Deployment) core.Version {
	return versionOf(s.pinsSourceRef(d.Target), d)
}

func (s *Service) successFilter(t core.Target, exclude core.Version) store.SuccessFilter {
	return store.SuccessFilter{Exclude: exclude, CommitBlocks: s.pinsSourceRef(t), Images: s.images(t)}
}

func (s *Service) selectTarget(ctx context.Context, tx Repository, req Request, bad core.Deployment) (core.Deployment, error) {
	if bad.Promoted() {
		return selectPromotedTarget(ctx, tx, req, bad)
	}
	running := s.version(bad)
	if !req.namesDeployment() && req.ToDigest == "" {
		to, err := tx.LastSuccessfulDeployment(ctx, req.Target, s.successFilter(req.Target, running))
		if errors.Is(err, core.ErrNotFound) {
			return core.Deployment{}, fmt.Errorf("%w: no earlier successful deployment of %s with another unblocked version", core.ErrNoRollbackTarget, req.Target)
		}
		return to, err
	}

	var to core.Deployment
	if req.namesDeployment() {
		d, err := requestedDeployment(ctx, tx, req)
		if err != nil {
			return core.Deployment{}, err
		}
		to = d
	} else {
		page, err := tx.ListDeployments(ctx, store.DeploymentFilter{
			App:         req.Target.App,
			Environment: req.Target.Environment,
			States:      []core.State{core.StateSucceeded},
			Digest:      req.ToDigest,
			Limit:       1,
		})
		if err != nil {
			return core.Deployment{}, err
		}
		if len(page.Items) == 0 {
			return core.Deployment{}, fmt.Errorf("%w: %s never deployed %s successfully", core.ErrInvalidRollback, req.Target, req.ToDigest)
		}
		to = page.Items[0]
	}

	switch {
	case to.Target != req.Target:
		return core.Deployment{}, fmt.Errorf("%w: deployment %d belongs to %s, not %s", core.ErrInvalidRollback, to.ID, to.Target, req.Target)
	case to.State != core.StateSucceeded:
		return core.Deployment{}, fmt.Errorf("%w: deployment %s is %s; only a succeeded deployment can be rolled back to", core.ErrInvalidRollback, to.Number.Ref(), to.State)
	case to.Digest == "":
		return core.Deployment{}, fmt.Errorf("%w: deployment %s has no digest", core.ErrInvalidRollback, to.Number.Ref())
	case !deployedImages(to, s.images(req.Target)):
		return core.Deployment{}, fmt.Errorf("%w: deployment %s pinned %s, not the images the app has now; deploy its commit instead", core.ErrInvalidRollback, to.Number.Ref(), strings.Join(to.Deployed().Repositories(), " and "))
	case to.ID == bad.ID, running.Matches(to):
		return core.Deployment{}, fmt.Errorf("%w: %s is what deployment %s runs; pick an earlier version", core.ErrInvalidRollback, s.version(to), bad.Number.Ref())
	}
	for _, ref := range blockRefs(s.pinsSourceRef(req.Target), to) {
		block, found, err := tx.ActiveBlock(ctx, req.Target, ref)
		if err != nil {
			return core.Deployment{}, err
		}
		if found {
			return core.Deployment{}, &core.BlockedError{Block: block}
		}
	}
	return to, nil
}

func blockFor(t core.Target, reason string, actor core.Actor, bad, to core.Deployment, plan contentPlan) core.Block {
	if bad.Promoted() {
		return contentBlockFor(t, reason, actor, bad, to, plan)
	}
	b := core.Block{
		Target:       t,
		Digest:       bad.Digest,
		Reason:       reason,
		CreatedBy:    actor.String(),
		DeploymentID: &bad.ID,
	}
	if bad.Commit.SHA != to.Commit.SHA {
		b.Commit = bad.Commit
	}
	if bad.Digest == to.Digest {
		b.Digest = ""
	}
	return b
}

func cancelQueuedDeploys(ctx context.Context, tx Repository, t core.Target, sha string, skip core.DeploymentID, actor string) ([]core.Deployment, error) {
	page, err := tx.ListDeployments(ctx, store.DeploymentFilter{
		App:         t.App,
		Environment: t.Environment,
		Kinds:       []core.Kind{core.KindDeploy},
		States:      []core.State{core.StateQueued},
		CommitSHA:   sha,
		Limit:       store.MaxPageSize,
	})
	if err != nil {
		return nil, err
	}
	var cancelled []core.Deployment
	for _, d := range page.Items {
		if d.ID == skip {
			continue
		}
		stopped, err := tx.TransitionDeployment(ctx, store.Transition{
			ID: d.ID, From: core.StateQueued, To: core.StateCancelled, Actor: actor, Message: cancelledBlockedQueue,
		})
		if err != nil {
			return nil, err
		}
		cancelled = append(cancelled, stopped)
	}
	return cancelled, nil
}

func rollbackAudit(req Request, r Result) (core.AuditEntry, error) {
	detail := rollbackDetail(r, req.Reason)
	if len(r.Migrations) > 0 {
		detail["migration_confirmed"] = true
		detail["migration_deployment_ids"] = deploymentIDs(r.Migrations)
	}
	return rollbackEntry(req.Target, req.Actor, req.Role, r.Rollback.ID, detail)
}

func rollbackEntry(t core.Target, actor core.Actor, role core.Role, rollbackID core.DeploymentID, detail map[string]any) (core.AuditEntry, error) {
	entry, err := auditEntry(core.AuditRollbackRequest, t, actor, role, detail)
	entry.DeploymentID = &rollbackID
	return entry, err
}

func rollbackDetail(r Result, reason string) map[string]any {
	detail := map[string]any{
		"rolled_back_deployment_id": r.RolledBack.ID,
		"to_deployment_id":          r.To.ID,
		"digest":                    r.To.Digest,
		"cancelled":                 nonNil(deploymentIDs(r.Cancelled)),
	}
	if r.Block != nil {
		detail["block_id"] = r.Block.ID
		if r.Block.Digest != "" {
			detail["blocked_digest"] = r.Block.Digest
		}
		if r.Block.Commit.SHA != "" {
			detail["blocked_commit"] = r.Block.Commit.SHA
		}
	}
	if reason != "" {
		detail["reason"] = reason
	}
	return detail
}

func (s *Service) Block(ctx context.Context, req BlockRequest) (core.Block, bool, error) {
	req.Reason = strings.TrimSpace(req.Reason)
	errs := []error{req.Target.Validate(), req.Ref.Validate(), req.Actor.Validate(), core.ValidateBlockReason(req.Reason)}
	if req.Reason == "" {
		errs = append(errs, errors.New("reason is required"))
	}
	if err := errors.Join(errs...); err != nil {
		return core.Block{}, false, fmt.Errorf("%w: %w", core.ErrInvalidBlock, err)
	}
	want := core.Block{
		Target:    req.Target,
		Digest:    req.Ref.Digest,
		Commit:    core.Commit{SHA: req.Ref.CommitSHA},
		Reason:    req.Reason,
		CreatedBy: req.Actor.String(),
	}
	if s.promoted(req.Target) {
		var err error
		if want, err = s.contentBlock(ctx, req); err != nil {
			return core.Block{}, false, err
		}
	}
	var (
		block   core.Block
		created bool
	)
	err := s.repo.InTx(ctx, func(tx Repository) error {
		var err error
		block, created, err = tx.CreateBlock(ctx, want)
		if err != nil || !created {
			return err
		}
		detail := map[string]any{
			"block_id": block.ID,
			"ref":      req.Ref.String(),
			"reason":   req.Reason,
		}
		if len(block.Files) > 0 {
			detail["files"] = core.BlockFilePaths(block.Files)
		}
		entry, err := auditEntry(core.AuditBlockCreate, req.Target, req.Actor, req.Role, detail)
		if err != nil {
			return err
		}
		return tx.RecordAudit(ctx, entry)
	})
	if err != nil {
		return core.Block{}, false, err
	}
	if created {
		s.logger.InfoContext(ctx, "blocked",
			slog.String("app", req.Target.String()),
			slog.String("subject", block.Subject()),
			slog.String("actor", req.Actor.String()),
			slog.String("reason", req.Reason),
		)
	}
	return block, created, nil
}

func (s *Service) Unblock(ctx context.Context, t core.Target, ref core.BlockRef, actor core.Actor, role core.Role) ([]core.Block, error) {
	if err := errors.Join(t.Validate(), ref.Validate(), actor.Validate()); err != nil {
		return nil, fmt.Errorf("%w: %w", core.ErrInvalidBlock, err)
	}
	var cleared []core.Block
	err := s.repo.InTx(ctx, func(tx Repository) error {
		var err error
		cleared, err = tx.ClearBlocks(ctx, t, ref, actor.String())
		if err != nil {
			return err
		}
		ids := make([]core.BlockID, 0, len(cleared))
		for _, b := range cleared {
			ids = append(ids, b.ID)
		}
		entry, err := auditEntry(core.AuditBlockClear, t, actor, role, map[string]any{
			"block_ids": ids,
			"ref":       ref.String(),
		})
		if err != nil {
			return err
		}
		return tx.RecordAudit(ctx, entry)
	})
	if err != nil {
		return nil, err
	}
	for _, b := range cleared {
		s.logger.InfoContext(ctx, "unblocked",
			slog.String("app", t.String()),
			slog.String("subject", b.Subject()),
			slog.String("actor", actor.String()),
		)
	}
	return cleared, nil
}

func (s *Service) ListBlocks(ctx context.Context, t core.Target) ([]core.Block, error) {
	return s.repo.ListBlocks(ctx, t, false)
}

func (s *Service) Blocked(ctx context.Context, t core.Target, commit core.Commit, digest core.Digest) (core.Block, bool, error) {
	return s.repo.ActiveBlock(ctx, t, core.BlockRef{Digest: digest, CommitSHA: commit.SHA})
}

func (s *Service) MarkHeld(ctx context.Context, id core.BlockID) error {
	return s.repo.MarkBlockHeld(ctx, id)
}

func (s *Service) PendingTrailers(ctx context.Context, t core.Target) (core.BlockTrailers, error) {
	return s.repo.PendingBlockTrailers(ctx, t)
}

func (s *Service) MarkMirrored(ctx context.Context, t core.Target, trailers core.BlockTrailers, commit core.Commit, id core.DeploymentID, leaseHolder string) error {
	return s.repo.MarkBlocksMirrored(ctx, t, trailers, commit, id, leaseHolder)
}

func auditEntry(action core.AuditAction, t core.Target, actor core.Actor, role core.Role, detail map[string]any) (core.AuditEntry, error) {
	data, err := json.Marshal(detail)
	if err != nil {
		return core.AuditEntry{}, fmt.Errorf("encode %s audit detail: %w", action, err)
	}
	return core.AuditEntry{Actor: actor, Role: role, Action: action, Target: &t, Detail: data}, nil
}

func crossingReason(crossed []core.Deployment) string {
	if len(crossed) == 0 {
		return ""
	}
	ids := make([]string, len(crossed))
	for i, d := range crossed {
		ids[i] = d.Number.Ref()
	}
	word := "deployment "
	if len(crossed) > 1 {
		word = "deployments "
	}
	return core.CleanMigrationReason("rolls back across " + word + strings.Join(ids, ", "))
}

func deploymentIDs(ds []core.Deployment) []core.DeploymentID {
	ids := make([]core.DeploymentID, len(ds))
	for i, d := range ds {
		ids[i] = d.ID
	}
	return ids
}

func nonNil(ids []core.DeploymentID) []core.DeploymentID {
	if ids == nil {
		return []core.DeploymentID{}
	}
	return ids
}

type nopObserver struct{}

func (nopObserver) RollbackRequested(string, Trigger) {}
