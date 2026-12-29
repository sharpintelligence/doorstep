package argocd

import (
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	MaxResources    = 20
	MaxMessageBytes = 512

	argoSynced          = "Synced"
	argoOutOfSync       = "OutOfSync"
	argoSyncFailed      = "SyncFailed"
	argoHookFailed      = "Failed"
	argoHookError       = "Error"
	argoHealthy         = "Healthy"
	argoProgressing     = "Progressing"
	argoDegraded        = "Degraded"
	argoSuspended       = "Suspended"
	argoMissing         = "Missing"
	conditionComparison = "ComparisonError"
	conditionSync       = "SyncError"
	conditionInvalid    = "InvalidSpecError"
)

func assessFor(app application, target Application, pin string, contains func(revision string) bool, carries func(base, head string) bool, now time.Time) core.SyncStatus {
	if pin == "" {
		return inspect(app, currentOperation(app), now)
	}
	candidates := candidateRevisions(app, target.Repository)
	if target.DeployBranch != "" {
		candidates, contains = branchRevisions(app, target.DeployBranch), nil
	}
	reached := slices.ContainsFunc(candidates, func(revision string) bool {
		if strings.EqualFold(revision, pin) {
			return true
		}
		return contains != nil && core.ValidateCommitSHA(revision) == nil && contains(revision)
	})
	op := currentOperation(app)
	if op == nil && reached {
		op = earlierOperation(app, target, pin, carries)
	}
	status := observed(app, op, now)
	status.Reached = reached
	if !status.Ready() {
		status.Failure = failure(app, op, status, pin, trackable(candidates))
	}
	return status
}

func inspect(app application, op *operationState, now time.Time) core.SyncStatus {
	status := observed(app, op, now)
	status.Failure = unreachableFailure(app, status)
	return status
}

func observed(app application, op *operationState, now time.Time) core.SyncStatus {
	revisions := app.revisions()
	status := core.SyncStatus{
		State:     syncState(app.Status.Sync.Status),
		Revision:  strings.Join(revisions, ", "),
		Revisions: slices.Clone(revisions),
		Health:    appHealth(app, op, now),
	}
	if reconciled, err := time.Parse(time.RFC3339, app.Status.ReconciledAt); err == nil {
		status.ReconciledAt = reconciled
	}
	if last := app.Status.OperationState; last != nil {
		status.LastOperation = last.revisions(app.multiSource())
	}
	if op != nil {
		status.OperationBehind = op != currentOperation(app)
		status.OperationPhase = op.Phase
		status.OperationMessage = cut(op.Message)
		if started, err := time.Parse(time.RFC3339, op.StartedAt); err == nil {
			status.OperationStartedAt = started
		}
		if finished, err := time.Parse(time.RFC3339, op.FinishedAt); err == nil {
			status.OperationFinishedAt = finished
		}
		status.HealthStale = !status.OperationInProgress() && healthStale(app, op)
	}
	return status
}

func candidateRevisions(app application, repository string) []string {
	if !app.multiSource() {
		return app.revisions()
	}
	revisions := app.Status.Sync.Revisions
	want := strings.ToLower(repository)
	var matched []string
	for i, source := range app.Spec.Sources {
		if i < len(revisions) && normaliseRepo(source.RepoURL) == want {
			matched = append(matched, revisions[i])
		}
	}
	if len(matched) > 0 {
		return matched
	}
	for _, revision := range revisions {
		if core.ValidateCommitSHA(revision) == nil {
			matched = append(matched, revision)
		}
	}
	return matched
}

func branchRevisions(app application, branch string) []string {
	specs := app.Spec.Sources
	revisions := app.Status.Sync.Revisions
	if !app.multiSource() {
		if app.Spec.Source == nil {
			return nil
		}
		specs, revisions = []appSource{*app.Spec.Source}, app.revisions()
	}
	var matched []string
	for i, source := range specs {
		if i < len(revisions) && source.TargetRevision == branch {
			matched = append(matched, revisions[i])
		}
	}
	return matched
}

func currentOperation(app application) *operationState {
	op := app.Status.OperationState
	if op == nil {
		return nil
	}
	if op.Phase == core.OperationRunning || op.Phase == core.OperationTerminating {
		return op
	}
	revisions := op.revisions(app.multiSource())
	if len(revisions) > 0 && slices.Equal(revisions, app.revisions()) {
		return op
	}
	return nil
}

func earlierOperation(app application, target Application, pin string, carries func(base, head string) bool) *operationState {
	op := app.Status.OperationState
	if op == nil || app.Status.Sync.Status != argoSynced || (op.Phase != core.OperationSucceeded && op.Phase != core.OperationFailed) {
		return nil
	}
	if _, err := time.Parse(time.RFC3339, op.FinishedAt); err != nil {
		return nil
	}
	at, synced := op.revisions(app.multiSource()), app.revisions()
	if len(at) != len(synced) {
		return nil
	}
	unchanged := func(base, head string) bool {
		if strings.EqualFold(base, head) {
			return true
		}
		return target.DeployBranch == "" && carries != nil &&
			core.ValidateCommitSHA(base) == nil && core.ValidateCommitSHA(head) == nil && carries(base, head)
	}
	found := false
	for i := range synced {
		if !app.gitOpsSource(target, i) {
			continue
		}
		switch {
		case unchanged(pin, at[i]) && unchanged(at[i], synced[i]):
			found = true
		case !strings.EqualFold(at[i], synced[i]):
			return nil
		}
	}
	if !found {
		return nil
	}
	return op
}

func healthStale(app application, op *operationState) bool {
	finished, err := time.Parse(time.RFC3339, op.FinishedAt)
	if err != nil {
		return false
	}
	reconciled, err := time.Parse(time.RFC3339, app.Status.ReconciledAt)
	return err == nil && reconciled.Before(finished)
}

func appHealth(app application, op *operationState, now time.Time) core.Health {
	observed := now
	if t, err := time.Parse(time.RFC3339, app.Status.ReconciledAt); err == nil {
		observed = t
	}
	return core.Health{
		Status:     healthStatus(app.Status.Health.Status),
		Message:    cut(app.Status.Health.Message),
		Resources:  resources(app, op),
		ObservedAt: observed,
	}
}

func resources(app application, op *operationState) []core.ResourceStatus {
	var out []core.ResourceStatus
	index := make(map[[4]string]int)
	add := func(r core.ResourceStatus) {
		key := [4]string{r.Group, r.Kind, r.Namespace, r.Name}
		if i, ok := index[key]; ok {
			if out[i].Message == "" {
				out[i].Message = r.Message
			}
			return
		}
		if len(out) == MaxResources {
			return
		}
		index[key] = len(out)
		out = append(out, r)
	}
	if op != nil && op.SyncResult != nil {
		for _, r := range op.SyncResult.Resources {
			if r.Status != argoSyncFailed && r.HookPhase != argoHookFailed && r.HookPhase != argoHookError {
				continue
			}
			add(core.ResourceStatus{
				Group: r.Group, Kind: r.Kind, Namespace: r.Namespace, Name: r.Name,
				Health: core.HealthUnknown, Sync: r.Status, Message: cut(r.Message),
			})
		}
	}
	for _, r := range app.Status.Resources {
		health := core.HealthUnknown
		var message string
		if r.Health != nil {
			health = healthStatus(r.Health.Status)
			message = r.Health.Message
		}
		if (r.Health == nil || health == core.HealthHealthy) && r.Status != argoOutOfSync {
			continue
		}
		add(core.ResourceStatus{
			Group: r.Group, Kind: r.Kind, Namespace: r.Namespace, Name: r.Name,
			Health: health, Sync: r.Status, Message: cut(message),
		})
	}
	return out
}

func workloads(app application) []core.Workload {
	var out []core.Workload
	for _, r := range app.Status.Resources {
		if len(out) == MaxResources {
			break
		}
		if r.Namespace == "" || r.Name == "" || !workloadKind(r.Group, r.Kind) {
			continue
		}
		w := core.Workload{Group: r.Group, Kind: r.Kind, Namespace: r.Namespace, Name: r.Name}
		if !slices.Contains(out, w) {
			out = append(out, w)
		}
	}
	return out
}

func workloadKind(group, kind string) bool {
	switch group {
	case "apps":
		return kind == "Deployment" || kind == "StatefulSet" || kind == "DaemonSet"
	case "argoproj.io":
		return kind == "Rollout"
	default:
		return false
	}
}

func trackable(candidates []string) bool {
	return len(candidates) == 0 || slices.ContainsFunc(candidates, func(revision string) bool {
		return core.ValidateCommitSHA(revision) == nil
	})
}

func failure(app application, op *operationState, status core.SyncStatus, pin string, trackable bool) *core.SyncFailure {
	automated := app.automatedSync()
	errorCondition := firstErrorCondition(app)
	unreachable := unreachableDetail(errorCondition, status)
	var reason core.SyncFailureReason
	var message string
	switch {
	case status.Reached && status.OperationPhase == core.OperationFailed:
		reason, message = core.SyncReasonFailed, withDetail("sync operation failed", status.OperationMessage)
	case !status.Reached && !trackable:
		reason, message = core.SyncReasonUntracked, untracked(status.Revision, pin)
	case unreachable != "":
		reason, message = core.SyncReasonRepoUnreachable, unreachableMessage(unreachable)
	case !status.Reached:
		reason, message = core.SyncReasonNotObserved, notObserved(status.Revision, pin, errorCondition)
	case status.OperationPhase == core.OperationError:
		reason, message = core.SyncReasonError, withDetail("sync operation errored", status.OperationMessage)
	case errorCondition != nil:
		reason, message = core.SyncReasonError, withDetail(errorCondition.Type, errorCondition.Message)
	case status.OperationInProgress():
		reason, message = core.SyncReasonRunning, withDetail("sync operation is still running", status.OperationMessage)
	case status.State != core.SyncSynced:
		reason, message = core.SyncReasonOutOfSync, outOfSync(app, automated)
	default:
		reason, message = unhealthy(status)
	}
	class := reason.Class(automated)
	if reason == core.SyncReasonFailed {
		class = operationFailureClass(op, status.OperationMessage)
	}
	return &core.SyncFailure{
		Reason:    reason,
		Class:     class,
		Message:   cut(message),
		Resources: slices.Clone(status.Health.Resources),
	}
}

func operationFailureClass(op *operationState, message string) core.FailureClass {
	messages := []string{message}
	if op != nil && op.SyncResult != nil {
		for _, r := range op.SyncResult.Resources {
			if r.HookPhase == argoHookFailed || r.HookPhase == argoHookError {
				return core.FailureVersion
			}
			if r.Status == argoSyncFailed {
				messages = append(messages, r.Message)
			}
		}
	}
	if slices.ContainsFunc(messages, invalidObject) {
		return core.FailureConfiguration
	}
	return core.FailureUnknown
}

func invalidObject(message string) bool {
	return strings.Contains(message, " is invalid: ")
}

func untracked(revision, pin string) string {
	return "Argo CD reports revision " + revision + ", which is not a Git commit, so it can never contain " + pin +
		"; point the Application's source at the GitOps repository"
}

func notObserved(revision, pin string, errorCondition *condition) string {
	message := "synced revision " + revision + " does not contain " + pin + " yet"
	if revision == "" {
		message = "Argo CD has not reported a synced revision yet; waiting for " + pin
	}
	if errorCondition != nil {
		message += "; " + errorCondition.Type + ": " + errorCondition.Message
	}
	return message
}

func outOfSync(app application, automated bool) string {
	message := "application is " + orUnknown(app.Status.Sync.Status)
	if !automated {
		message += "; automated sync is disabled, so the application must be synced by hand"
	}
	return message
}

func unhealthy(status core.SyncStatus) (core.SyncFailureReason, string) {
	switch {
	case status.HealthStale:
		return core.SyncReasonProgressing, "waiting for Argo CD to reassess health after the sync operation finished"
	case status.Health.Status == core.HealthDegraded:
		return core.SyncReasonDegraded, healthMessage(status.Health)
	case status.Health.Status == core.HealthMissing:
		return core.SyncReasonMissing, healthMessage(status.Health)
	case status.Health.Status == core.HealthSuspended:
		return core.SyncReasonSuspended, healthMessage(status.Health)
	}
	return core.SyncReasonProgressing, healthMessage(status.Health)
}

func healthMessage(h core.Health) string {
	message := "application health is " + string(h.Status)
	if h.Message != "" {
		message += ": " + h.Message
	}
	for _, r := range h.Resources {
		if r.Health != core.HealthHealthy && r.Message != "" {
			return message + "; " + r.Kind + " " + r.Name + ": " + r.Message
		}
	}
	return message
}

func firstErrorCondition(app application) *condition {
	for i, c := range app.Status.Conditions {
		switch c.Type {
		case conditionComparison, conditionSync, conditionInvalid:
			return &app.Status.Conditions[i]
		}
	}
	return nil
}

func syncState(status string) core.SyncState {
	switch status {
	case argoSynced:
		return core.SyncSynced
	case argoOutOfSync:
		return core.SyncOutOfSync
	default:
		return core.SyncUnknown
	}
}

func healthStatus(status string) core.HealthStatus {
	switch status {
	case argoHealthy:
		return core.HealthHealthy
	case argoProgressing:
		return core.HealthProgressing
	case argoDegraded:
		return core.HealthDegraded
	case argoSuspended:
		return core.HealthSuspended
	case argoMissing:
		return core.HealthMissing
	default:
		return core.HealthUnknown
	}
}

func withDetail(summary, detail string) string {
	if detail == "" {
		return summary
	}
	return summary + ": " + detail
}

func orUnknown(s string) string {
	if s == "" {
		return "Unknown"
	}
	return s
}

func cut(s string) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= MaxMessageBytes {
		return s
	}
	end := MaxMessageBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
