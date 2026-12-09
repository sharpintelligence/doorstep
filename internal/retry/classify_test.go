package retry_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/engine"
	"github.com/sharpintelligence/doorstep/internal/retry"
)

const (
	digestNew   = core.Digest("sha256:2222222222222222222222222222222222222222222222222222222222222222")
	digestOld   = core.Digest("sha256:1111111111111111111111111111111111111111111111111111111111111111")
	digestOther = core.Digest("sha256:3333333333333333333333333333333333333333333333333333333333333333")
	image       = "ghcr.io/example-user/blog@"
)

func crashed(verdict core.FailureClass, digest core.Digest, nodes ...string) retry.Diagnosis {
	d := retry.Diagnosis{Verdict: verdict, Digest: digest, Nodes: nodes}
	for _, node := range nodes {
		d.Findings = append(d.Findings, retry.Finding{Signal: retry.SignalCrashLoop, Node: node, Reason: "Error", ExitCode: 1, Pods: 1})
	}
	return d
}

func deployment() core.Deployment {
	return core.Deployment{ID: 42, Target: core.AppTarget("blog"), Kind: core.KindDeploy, State: core.StateSyncing, Digest: digestNew, PreviousDigest: digestOld, PinCommitSHA: pinCommit}
}

func syncFailure(reason core.SyncFailureReason, class core.FailureClass, message string) engine.Failure {
	return engine.Failure{
		Deployment: deployment(),
		Stage:      core.StateSyncing,
		Class:      class,
		Reason:     "Argo CD did not sync and become healthy within 10m0s",
		Sync:       &core.SyncFailure{Reason: reason, Class: class, Message: message},
		Attempt:    1,
	}
}

func degraded(message string) engine.Failure {
	return syncFailure(core.SyncReasonDegraded, core.FailureVersion, message)
}

func stayedDegraded(message string, change func(*core.Deployment)) engine.Failure {
	f := syncFailure(core.SyncReasonStayedDegraded, core.FailureVersion, message)
	if change != nil {
		change(&f.Deployment)
	}
	return f
}

func crashLooping(change func(*core.Deployment)) engine.Failure {
	f := syncFailure(core.SyncReasonCrashLooping, core.FailureVersion, "pod blog/a of the new version on node pi-1 has been in CrashLoopBackOff for 1m0s: container app exited with code 1")
	if change != nil {
		change(&f.Deployment)
	}
	return f
}

const pinCommit = "89abcdef0123456789abcdef0123456789abcdef"

func secondAttempt(f engine.Failure) engine.Failure {
	f.Attempt = 2
	return f
}

func stayedBefore(pin string) retry.Diagnosis {
	return retry.Diagnosis{Verdict: core.FailureUnknown, Attempt: 1, SyncReason: core.SyncReasonStayedDegraded, PinCommit: pin}
}

func rollback(d *core.Deployment) {
	d.Kind = core.KindRollback
}

func promoted(d *core.Deployment) {
	d.Image, d.Digest, d.PreviousDigest = core.ImageRef{}, "", ""
}

type podOption func(*core.PodStatus)

func pod(name, node string, digest core.Digest, opts ...podOption) core.PodStatus {
	p := core.PodStatus{Namespace: "blog", Name: name, Node: node, Images: []string{image + string(digest)}, Phase: "Running", Scheduled: node != ""}
	for _, opt := range opts {
		opt(&p)
	}
	return p
}

func ready(p *core.PodStatus) {
	p.Ready = true
	p.Containers = []core.ContainerStatus{{Name: "app", Ready: true}}
}

func waiting(reason string) podOption {
	return func(p *core.PodStatus) {
		p.Containers = append(p.Containers, core.ContainerStatus{Name: "app", Waiting: reason, Message: reason + " detail"})
	}
}

func crashing(exitCode int) podOption {
	return func(p *core.PodStatus) {
		p.Containers = append(p.Containers, core.ContainerStatus{Name: "app", Restarts: 4, Waiting: "CrashLoopBackOff", Terminated: "Error", ExitCode: exitCode})
	}
}

func oomKilled(p *core.PodStatus) {
	p.Containers = append(p.Containers, core.ContainerStatus{Name: "app", Restarts: 2, Waiting: "CrashLoopBackOff", Terminated: "OOMKilled", ExitCode: 137})
}

func pending(p *core.PodStatus) {
	p.Phase = "Pending"
	p.Scheduled = false
	p.Node = ""
	p.Message = "0/3 nodes are available: 3 Insufficient memory."
}

func reason(r string) podOption {
	return func(p *core.PodStatus) {
		p.Phase = "Failed"
		p.Reason = r
	}
}

func terminating(phase string) podOption {
	return func(p *core.PodStatus) {
		p.Terminating = true
		p.Phase = phase
	}
}

func TestClassify(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		in           retry.Input
		wantVerdict  core.FailureClass
		wantSignals  []retry.Signal
		wantNodes    []string
		wantSummary  string
		wantEvidence string
	}{
		{
			name:        "failure outside syncing keeps the engine's class",
			in:          retry.Input{Failure: engine.Failure{Deployment: deployment(), Stage: core.StateVerifying, Class: core.FailureVersion, Reason: "after gates failed: health"}},
			wantVerdict: core.FailureVersion,
			wantSummary: "version: after gates failed: health",
		},
		{
			name:        "syncing failure without an Argo CD failure",
			in:          retry.Input{Failure: engine.Failure{Deployment: deployment(), Stage: core.StateSyncing, Class: core.FailureConfiguration, Reason: "app blog is not configured"}},
			wantVerdict: core.FailureConfiguration,
			wantSummary: "configuration: app blog is not configured",
		},
		{
			name:        "application not found",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonNotFound, core.FailureConfiguration, "application argocd/blog not found")},
			wantVerdict: core.FailureConfiguration,
			wantSummary: "configuration: not_found: application argocd/blog not found",
		},
		{
			name:        "forbidden",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonForbidden, core.FailureConfiguration, "rbac")},
			wantVerdict: core.FailureConfiguration,
			wantSummary: "configuration: forbidden: rbac",
		},
		{
			name: "unreachable repository is transient whatever the pods show",
			in: retry.Input{
				Failure:       syncFailure(core.SyncReasonRepoUnreachable, core.FailureTransient, "Argo CD cannot reach the repository: ComparisonError: failed to list refs: dial tcp 10.0.0.1:22: connect: connection timed out"),
				Pods:          []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1)), pod("b", "pi-2", digestNew, crashing(1))},
				PodsInspected: true,
			},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: Argo CD cannot reach the repository: ComparisonError: failed to list refs: dial tcp 10.0.0.1:22: connect: connection timed out",
		},
		{
			name:        "untracked revision",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonUntracked, core.FailureConfiguration, "HEAD")},
			wantVerdict: core.FailureConfiguration,
			wantSummary: "configuration: untracked_revision: HEAD",
		},
		{
			name:        "out of sync with manual sync",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonOutOfSync, core.FailureConfiguration, "sync by hand")},
			wantVerdict: core.FailureConfiguration,
			wantSummary: "configuration: out_of_sync: sync by hand",
		},
		{
			name:        "out of sync with automated sync",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonOutOfSync, core.FailureUnknown, "application is OutOfSync")},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: out_of_sync: application is OutOfSync",
		},
		{
			name:        "sync failed in a hook is the version even when pods look transient",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonFailed, core.FailureVersion, "migration hook failed"), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, waiting("ImagePullBackOff"))}},
			wantVerdict: core.FailureVersion,
			wantSummary: "version: Argo CD sync failed: migration hook failed",
		},
		{
			name:        "sync failed outside a hook falls through to pod signals",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonFailed, core.FailureUnknown, "one or more objects failed to apply"), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, waiting("ImagePullBackOff"))}},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: image pull failing on node pi-1",
			wantSignals: []retry.Signal{retry.SignalImagePull},
		},
		{
			name:        "sync failed outside a hook without signals is unknown",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonFailed, core.FailureUnknown, "failed calling webhook")},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: sync_failed: failed calling webhook",
		},
		{
			name:        "sync failed on an invalid object is configuration",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonFailed, core.FailureConfiguration, "is invalid: spec.replicas")},
			wantVerdict: core.FailureConfiguration,
			wantSummary: "configuration: sync_failed: is invalid: spec.replicas",
		},
		{
			name:        "degraded without signals is unknown",
			in:          retry.Input{Failure: degraded("application health is degraded")},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: degraded: application health is degraded",
		},
		{
			name:        "stayed degraded on the Application alone is unknown on the first attempt",
			in:          retry.Input{Failure: stayedDegraded("application health is degraded", nil)},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: stayed_degraded: application health is degraded",
		},
		{
			name:        "stayed degraded on the Application alone is the version when an earlier attempt stayed degraded",
			in:          retry.Input{Failure: secondAttempt(stayedDegraded("application health is degraded", nil)), Earlier: []retry.Diagnosis{stayedBefore(pinCommit)}},
			wantVerdict: core.FailureVersion,
			wantSummary: "version: stayed_degraded: application health is degraded; the Application stayed degraded after the sync in an earlier attempt too",
		},
		{
			name: "stayed degraded counts only earlier stayed degraded attempts at the same pin",
			in: retry.Input{Failure: secondAttempt(stayedDegraded("application health is degraded", nil)), Earlier: []retry.Diagnosis{
				{Verdict: core.FailureUnknown, SyncReason: core.SyncReasonDegraded, PinCommit: pinCommit},
				{Verdict: core.FailureUnknown, SyncReason: core.SyncReasonProgressing, PinCommit: pinCommit},
				stayedBefore("0123456789abcdef0123456789abcdef01234567"),
				stayedBefore(""),
			}},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: stayed_degraded: application health is degraded",
		},
		{
			name:        "stayed degraded on a rollback stays unknown after an earlier stayed degraded attempt",
			in:          retry.Input{Failure: secondAttempt(stayedDegraded("application health is degraded", rollback)), Earlier: []retry.Diagnosis{stayedBefore(pinCommit)}},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: stayed_degraded: application health is degraded",
		},
		{
			name:        "stayed degraded past the progress deadline is not a transient sign",
			in:          retry.Input{Failure: stayedDegraded(`application health is Degraded; Deployment blog: Deployment "blog" exceeded its progress deadline`, nil)},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: pods running but not ready; pods that never become ready do not show whether the node or the release is at fault",
			wantSignals: []retry.Signal{retry.SignalNotReady},
		},
		{
			name:        "stayed degraded past the progress deadline again is the version",
			in:          retry.Input{Failure: secondAttempt(stayedDegraded(`application health is Degraded; Deployment blog: Deployment "blog" exceeded its progress deadline`, nil)), Earlier: []retry.Diagnosis{stayedBefore(pinCommit)}},
			wantVerdict: core.FailureVersion,
			wantSummary: "version: pods running but not ready; the Application stayed degraded after the sync in an earlier attempt too",
		},
		{
			name:        "stayed degraded with a crash loop only in the text is unknown on the first attempt",
			in:          retry.Input{Failure: stayedDegraded("application health is degraded; Deployment blog: CrashLoopBackOff", nil)},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: crash loop; no evidence yet whether the node or the release is at fault",
			wantSignals: []retry.Signal{retry.SignalCrashLoop},
		},
		{
			name:         "stayed degraded with a crash loop only in the text is the version when an earlier attempt stayed degraded",
			in:           retry.Input{Failure: secondAttempt(stayedDegraded("application health is degraded; Deployment blog: CrashLoopBackOff", nil)), Earlier: []retry.Diagnosis{stayedBefore(pinCommit)}},
			wantVerdict:  core.FailureVersion,
			wantSummary:  "version: crash loop; the Application stayed degraded after the sync in an earlier attempt too",
			wantSignals:  []retry.Signal{retry.SignalCrashLoop},
			wantEvidence: "earlier attempt",
		},
		{
			name:         "crash looping new pods are the version on the first attempt",
			in:           retry.Input{Failure: crashLooping(nil), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1))}, PodsInspected: true},
			wantVerdict:  core.FailureVersion,
			wantSummary:  "version: crash loop (exit code 1) on node pi-1; the new version's pods kept crashing during the sync",
			wantSignals:  []retry.Signal{retry.SignalCrashLoop},
			wantEvidence: "kept crashing",
		},
		{
			name:        "crash looping new pods are the version from the text when pod reads fail at classification",
			in:          retry.Input{Failure: crashLooping(nil)},
			wantVerdict: core.FailureVersion,
			wantSignals: []retry.Signal{retry.SignalCrashLoop},
			wantSummary: "version: crash loop; the new version's pods kept crashing during the sync",
		},
		{
			name:        "crash looping new pods that have come up since are still the version",
			in:          retry.Input{Failure: crashLooping(nil), Pods: []core.PodStatus{pod("a", "pi-1", digestNew)}, PodsInspected: true},
			wantVerdict: core.FailureVersion,
			wantSummary: "version: pods running but not ready on node pi-1; the new version's pods kept crashing during the sync",
			wantSignals: []retry.Signal{retry.SignalNotReady},
		},
		{
			name:         "crash looping new pods next to an unhealthy previous pod are the hardware",
			in:           retry.Input{Failure: crashLooping(nil), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1)), pod("b", "pi-1", digestOld)}, PodsInspected: true},
			wantVerdict:  core.FailureTransient,
			wantSummary:  "transient: crash loop (exit code 1) on node pi-1; the previous version is also unhealthy on node pi-1 (hardware, not the release)",
			wantEvidence: "previous version is also unhealthy",
		},
		{
			name:        "crash looping pods on a rollback are unknown",
			in:          retry.Input{Failure: crashLooping(rollback), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1))}, PodsInspected: true},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: crash loop (exit code 1) on node pi-1; no evidence yet whether the node or the release is at fault",
		},
		{
			name:         "stayed degraded with pods crash-looping on one node is the version on the first attempt",
			in:           retry.Input{Failure: stayedDegraded("x", nil), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1))}, PodsInspected: true},
			wantVerdict:  core.FailureVersion,
			wantSummary:  "version: crash loop (exit code 1) on node pi-1; the new version's pods fail while the Application stayed degraded after the sync",
			wantEvidence: "pods fail",
		},
		{
			name:        "stayed degraded on a promoted app with a crash loop is unknown on the first attempt",
			in:          retry.Input{Failure: stayedDegraded("x", promoted), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1))}, PodsInspected: true},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: crash loop (exit code 1) on node pi-1; no evidence yet whether the node or the release is at fault",
		},
		{
			name:         "stayed degraded on a promoted app with a crash loop is the version when an earlier attempt stayed degraded",
			in:           retry.Input{Failure: secondAttempt(stayedDegraded("x", promoted)), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1))}, PodsInspected: true, Earlier: []retry.Diagnosis{stayedBefore(pinCommit)}},
			wantVerdict:  core.FailureVersion,
			wantSummary:  "version: crash loop (exit code 1) on node pi-1; the Application stayed degraded after the sync in an earlier attempt too",
			wantEvidence: "earlier attempt",
		},
		{
			name:        "stayed degraded with only pods of other images crash-looping is unknown on the first attempt",
			in:          retry.Input{Failure: stayedDegraded("x", nil), Pods: []core.PodStatus{pod("db", "pi-1", digestOther, crashing(1))}, PodsInspected: true},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: crash loop (exit code 1) on node pi-1; no evidence yet whether the node or the release is at fault",
			wantSignals: []retry.Signal{retry.SignalCrashLoop},
		},
		{
			name:        "stayed degraded with only pods of other images crash-looping is the version when an earlier attempt stayed degraded",
			in:          retry.Input{Failure: secondAttempt(stayedDegraded("x", nil)), Pods: []core.PodStatus{pod("db", "pi-1", digestOther, crashing(1))}, PodsInspected: true, Earlier: []retry.Diagnosis{stayedBefore(pinCommit)}},
			wantVerdict: core.FailureVersion,
			wantSummary: "version: crash loop (exit code 1) on node pi-1; the Application stayed degraded after the sync in an earlier attempt too",
		},
		{
			name:        "stayed degraded with a never-ready new pod beside a crash-looping pod of another image is unknown",
			in:          retry.Input{Failure: stayedDegraded("x", nil), Pods: []core.PodStatus{pod("a", "pi-1", digestNew), pod("db", "pi-2", digestOther, crashing(1))}, PodsInspected: true},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: pods running but not ready on node pi-1; pods that never become ready do not show whether the node or the release is at fault",
			wantSignals: []retry.Signal{retry.SignalNotReady},
		},
		{
			name:         "stayed degraded with a crash-looping new pod beside a crash-looping pod of another image is the version",
			in:           retry.Input{Failure: stayedDegraded("x", nil), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1)), pod("db", "pi-2", digestOther, crashing(2))}, PodsInspected: true},
			wantVerdict:  core.FailureVersion,
			wantSummary:  "version: crash loop (exit code 1) on node pi-1; the new version's pods fail while the Application stayed degraded after the sync",
			wantNodes:    []string{"pi-1"},
			wantEvidence: "pods fail",
		},
		{
			name:        "stayed degraded with new pods that never become ready is unknown on the first attempt",
			in:          retry.Input{Failure: stayedDegraded("x", nil), Pods: []core.PodStatus{pod("a", "pi-1", digestNew)}, PodsInspected: true},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: pods running but not ready on node pi-1; pods that never become ready do not show whether the node or the release is at fault",
			wantSignals: []retry.Signal{retry.SignalNotReady},
		},
		{
			name:        "stayed degraded with new pods that never become ready is the version when an earlier attempt stayed degraded",
			in:          retry.Input{Failure: secondAttempt(stayedDegraded("x", nil)), Pods: []core.PodStatus{pod("a", "pi-1", digestNew)}, PodsInspected: true, Earlier: []retry.Diagnosis{stayedBefore(pinCommit)}},
			wantVerdict: core.FailureVersion,
			wantSummary: "version: pods running but not ready on node pi-1; the Application stayed degraded after the sync in an earlier attempt too",
		},
		{
			name:        "stayed degraded with containers stuck creating is unknown on the first attempt",
			in:          retry.Input{Failure: stayedDegraded("x", nil), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, waiting("ContainerCreating"))}, PodsInspected: true},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: containers stuck creating on node pi-1; pods that never become ready do not show whether the node or the release is at fault",
			wantSignals: []retry.Signal{retry.SignalContainerCreating},
		},
		{
			name:        "stayed degraded with unschedulable pods is transient",
			in:          retry.Input{Failure: stayedDegraded("x", nil), Pods: []core.PodStatus{pod("a", "", digestNew, pending)}, PodsInspected: true},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: pods cannot be scheduled",
		},
		{
			name:        "stayed degraded with failing image pulls is transient",
			in:          retry.Input{Failure: stayedDegraded("x", nil), Pods: []core.PodStatus{pod("a", "pi-3", digestNew, waiting("ImagePullBackOff"))}, PodsInspected: true},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: image pull failing on node pi-3",
			wantSignals: []retry.Signal{retry.SignalImagePull},
		},
		{
			name: "stayed degraded where the previous version is also unhealthy on the node is transient",
			in: retry.Input{Failure: stayedDegraded("x", nil), PodsInspected: true, Pods: []core.PodStatus{
				pod("new", "pi-2", digestNew, crashing(1)),
				pod("old", "pi-2", digestOld, waiting("CrashLoopBackOff")),
			}},
			wantVerdict:  core.FailureTransient,
			wantSummary:  "transient: crash loop (exit code 1) on node pi-2; the previous version is also unhealthy on node pi-2 (hardware, not the release)",
			wantEvidence: "hardware",
		},
		{
			name:        "progressing without signals",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonProgressing, core.FailureUnknown, "application health is progressing")},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: progressing: application health is progressing",
		},
		{
			name:        "unavailable without signals keeps its transient class",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonUnavailable, core.FailureTransient, "connection refused")},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: unavailable: connection refused",
		},
		{
			name:        "image pull",
			in:          retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{pod("a", "pi-3", digestNew, waiting("ErrImagePull")), pod("b", "pi-3", digestNew, waiting("ImagePullBackOff"))}},
			wantVerdict: core.FailureTransient,
			wantSignals: []retry.Signal{retry.SignalImagePull, retry.SignalImagePull},
			wantNodes:   []string{"pi-3"},
			wantSummary: "transient: image pull failing on node pi-3",
		},
		{
			name:        "unschedulable",
			in:          retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{pod("a", "", digestNew, pending)}},
			wantVerdict: core.FailureTransient,
			wantSignals: []retry.Signal{retry.SignalUnschedulable},
			wantSummary: "transient: pods cannot be scheduled",
		},
		{
			name:        "evicted",
			in:          retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, reason("Evicted"))}},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: pods evicted on node pi-1",
			wantSignals: []retry.Signal{retry.SignalEvicted},
		},
		{
			name:        "node lost",
			in:          retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{pod("a", "pi-2", digestNew, reason("NodeLost"))}},
			wantVerdict: core.FailureTransient,
			wantSignals: []retry.Signal{retry.SignalNodeLost},
			wantSummary: "transient: node lost on node pi-2",
		},
		{
			name:        "terminating on an unreachable node",
			in:          retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{pod("a", "pi-2", digestNew, terminating("Unknown"))}},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: node lost on node pi-2",
			wantSignals: []retry.Signal{retry.SignalNodeLost},
		},
		{
			name:        "terminating pods are otherwise ignored",
			in:          retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{pod("a", "pi-2", digestNew, terminating("Running"))}},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: degraded: x",
		},
		{
			name:        "container creating",
			in:          retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, waiting("ContainerCreating"))}},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: containers stuck creating on node pi-1",
			wantSignals: []retry.Signal{retry.SignalContainerCreating},
		},
		{
			name:        "running without restarts but not ready is a probe timeout",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonProgressing, core.FailureUnknown, "x"), Pods: []core.PodStatus{pod("a", "pi-1", digestNew)}},
			wantVerdict: core.FailureTransient,
			wantSignals: []retry.Signal{retry.SignalNotReady},
			wantSummary: "transient: pods running but not ready on node pi-1",
		},
		{
			name:        "invalid image name is the version",
			in:          retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, waiting("InvalidImageName")), pod("b", "pi-2", digestNew, waiting("ImagePullBackOff"))}},
			wantVerdict: core.FailureVersion,
			wantSignals: []retry.Signal{retry.SignalBadImage, retry.SignalImagePull},
			wantSummary: "version: image cannot be started on node pi-1; image pull failing on node pi-2; the image cannot be started",
		},
		{
			name:        "run container error is the version",
			in:          retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, waiting("RunContainerError"))}},
			wantVerdict: core.FailureVersion,
			wantSummary: "version: image cannot be started on node pi-1; the image cannot be started",
			wantSignals: []retry.Signal{retry.SignalBadImage},
		},
		{
			name:         "crash loop with no evidence is unknown",
			in:           retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1))}},
			wantVerdict:  core.FailureUnknown,
			wantSignals:  []retry.Signal{retry.SignalCrashLoop},
			wantSummary:  "unknown: crash loop (exit code 1) on node pi-1; no evidence yet whether the node or the release is at fault",
			wantEvidence: "no evidence yet",
		},
		{
			name: "previous version also unhealthy on the node",
			in: retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{
				pod("a", "pi-3", digestNew, crashing(1)),
				pod("old", "pi-3", digestOld, crashing(139)),
			}},
			wantVerdict:  core.FailureTransient,
			wantSummary:  "transient: crash loop (exit code 1) on node pi-3; the previous version is also unhealthy on node pi-3 (hardware, not the release)",
			wantSignals:  []retry.Signal{retry.SignalCrashLoop},
			wantEvidence: "the previous version is also unhealthy on node pi-3 (hardware, not the release)",
		},
		{
			name: "node failed other versions recently",
			in: retry.Input{
				Failure: degraded("x"),
				Pods:    []core.PodStatus{pod("a", "pi-3", digestNew, oomKilled)},
				Recent:  []retry.Diagnosis{crashed(core.FailureTransient, digestOther, "pi-3")},
			},
			wantVerdict:  core.FailureTransient,
			wantSummary:  "transient: out of memory (OOMKilled) on node pi-3; other versions crashed on node pi-3 in the last 7 days (hardware, not the release)",
			wantSignals:  []retry.Signal{retry.SignalOOMKilled},
			wantEvidence: "other versions crashed on node pi-3 in the last 7 days",
		},
		{
			name: "an unknown crash of another version points at the node",
			in: retry.Input{
				Failure: degraded("x"),
				Pods:    []core.PodStatus{pod("a", "pi-3", digestNew, crashing(1))},
				Recent:  []retry.Diagnosis{crashed(core.FailureUnknown, digestOther, "pi-3")},
			},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: crash loop (exit code 1) on node pi-3; other versions crashed on node pi-3 in the last 7 days (hardware, not the release)",
		},
		{
			name: "a crash of another version later found version-caused does not blame the node",
			in: retry.Input{
				Failure: degraded("x"),
				Pods:    []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1))},
				Recent: []retry.Diagnosis{
					crashed(core.FailureUnknown, digestOther, "pi-1"),
					crashed(core.FailureVersion, digestOther, "pi-1", "pi-2"),
				},
			},
			wantVerdict:  core.FailureUnknown,
			wantSummary:  "unknown: crash loop (exit code 1) on node pi-1; no evidence yet whether the node or the release is at fault",
			wantEvidence: "no evidence yet",
		},
		{
			name: "non-crash findings of other versions do not blame the node",
			in: retry.Input{
				Failure: degraded("x"),
				Pods:    []core.PodStatus{pod("a", "pi-3", digestNew, crashing(1))},
				Recent: []retry.Diagnosis{{
					Verdict: core.FailureTransient, Digest: digestOther, Nodes: []string{"pi-3"},
					Findings: []retry.Finding{{Signal: retry.SignalImagePull, Node: "pi-3", Pods: 1}},
				}},
			},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: crash loop (exit code 1) on node pi-3; no evidence yet whether the node or the release is at fault",
		},
		{
			name: "a terminating previous pod is not evidence against the node",
			in: retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{
				pod("a", "pi-3", digestNew, crashing(1)),
				pod("old", "pi-3", digestOld, terminating("Running")),
			}},
			wantVerdict:  core.FailureUnknown,
			wantSummary:  "unknown: crash loop (exit code 1) on node pi-3; no evidence yet whether the node or the release is at fault",
			wantEvidence: "no evidence yet",
		},
		{
			name: "same crash on two nodes in one attempt",
			in: retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{
				pod("a", "pi-1", digestNew, crashing(1)),
				pod("b", "pi-2", digestNew, crashing(1)),
			}},
			wantVerdict:  core.FailureVersion,
			wantNodes:    []string{"pi-1", "pi-2"},
			wantSummary:  "version: crash loop (exit code 1) on nodes pi-1, pi-2; the same crash_loop (Error, exit code 1) on 2 nodes: pi-1, pi-2",
			wantEvidence: "on 2 nodes",
		},
		{
			name: "same crash across attempts",
			in: retry.Input{
				Failure: degraded("x"),
				Pods:    []core.PodStatus{pod("a", "pi-2", digestNew, crashing(1))},
				Earlier: []retry.Diagnosis{{Findings: []retry.Finding{{Signal: retry.SignalCrashLoop, Node: "pi-1", Reason: "Error", ExitCode: 1, Pods: 1}}}},
			},
			wantVerdict:  core.FailureVersion,
			wantSummary:  "version: crash loop (exit code 1) on node pi-2; the same crash_loop (Error, exit code 1) on 2 nodes: pi-1, pi-2",
			wantEvidence: "the same crash_loop (Error, exit code 1) on 2 nodes: pi-1, pi-2",
		},
		{
			name: "different exit codes on two nodes are not the same crash",
			in: retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{
				pod("a", "pi-1", digestNew, crashing(1)),
				pod("b", "pi-2", digestNew, crashing(2)),
			}},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: crash loop (exit code 1) on nodes pi-1, pi-2; no evidence yet whether the node or the release is at fault",
		},
		{
			name: "same crash twice on one node is not enough",
			in: retry.Input{
				Failure: degraded("x"),
				Pods:    []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1)), pod("b", "pi-1", digestNew, crashing(1))},
				Earlier: []retry.Diagnosis{{Findings: []retry.Finding{{Signal: retry.SignalCrashLoop, Node: "pi-1", Reason: "Error", ExitCode: 1}}}},
			},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: crash loop (exit code 1) on node pi-1; no evidence yet whether the node or the release is at fault",
			wantSignals: []retry.Signal{retry.SignalCrashLoop, retry.SignalCrashLoop},
			wantNodes:   []string{"pi-1"},
		},
		{
			name: "previous version is ready on the same node",
			in: retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{
				pod("a", "pi-1", digestNew, oomKilled),
				pod("old", "pi-1", digestOld, ready),
			}},
			wantVerdict:  core.FailureVersion,
			wantSummary:  "version: out of memory (OOMKilled) on node pi-1; the previous version runs fine on node pi-1",
			wantEvidence: "the previous version runs fine on node pi-1",
		},
		{
			name: "a repeated crash wins over node history",
			in: retry.Input{
				Failure: degraded("x"),
				Pods:    []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1)), pod("b", "pi-2", digestNew, crashing(1))},
				Recent:  []retry.Diagnosis{crashed(core.FailureTransient, digestOther, "pi-2")},
			},
			wantVerdict:  core.FailureVersion,
			wantSummary:  "version: crash loop (exit code 1) on nodes pi-1, pi-2; the same crash_loop (Error, exit code 1) on 2 nodes: pi-1, pi-2",
			wantEvidence: "on 2 nodes",
		},
		{
			name: "the previous version failing on the node wins over a repeated crash",
			in: retry.Input{
				Failure: degraded("x"),
				Pods: []core.PodStatus{
					pod("a", "pi-1", digestNew, crashing(1)), pod("b", "pi-2", digestNew, crashing(1)),
					pod("old", "pi-2", digestOld, crashing(1)),
				},
			},
			wantVerdict:  core.FailureTransient,
			wantSummary:  "transient: crash loop (exit code 1) on nodes pi-1, pi-2; the previous version is also unhealthy on node pi-2 (hardware, not the release)",
			wantEvidence: "the previous version is also unhealthy on node pi-2",
		},
		{
			name: "the same crash across attempts wins over node history",
			in: retry.Input{
				Failure: degraded("x"),
				Pods:    []core.PodStatus{pod("a", "pi-1", digestNew, crashing(1))},
				Earlier: []retry.Diagnosis{crashed(core.FailureTransient, digestNew, "pi-2")},
				Recent:  []retry.Diagnosis{crashed(core.FailureTransient, digestOther, "pi-1")},
			},
			wantVerdict: core.FailureVersion,
			wantSummary: "version: crash loop (exit code 1) on node pi-1; the same crash_loop (Error, exit code 1) on 2 nodes: pi-1, pi-2",
		},
		{
			name: "single-node homelab with an earlier failure of another version",
			in: retry.Input{
				Failure: degraded("x"),
				Pods:    []core.PodStatus{pod("a", "homelab", digestNew, crashing(1))},
				Recent:  []retry.Diagnosis{crashed(core.FailureTransient, digestOther, "homelab")},
			},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: crash loop (exit code 1) on node homelab; other versions crashed on node homelab in the last 7 days (hardware, not the release)",
		},
		{
			name: "single-node homelab with a healthy previous version",
			in: retry.Input{
				Failure: degraded("x"),
				Pods:    []core.PodStatus{pod("a", "homelab", digestNew, crashing(1)), pod("old", "homelab", digestOld, ready)},
			},
			wantVerdict: core.FailureVersion,
			wantSummary: "version: crash loop (exit code 1) on node homelab; the previous version runs fine on node homelab",
		},
		{
			name: "healthy pods and previous pods give no signal",
			in: retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{
				pod("a", "pi-1", digestNew, ready),
				pod("old", "pi-2", digestOld, waiting("ImagePullBackOff")),
			}},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: degraded: x",
		},
		{
			name: "pods without a matching image count as new",
			in: retry.Input{Failure: degraded("x"), Pods: []core.PodStatus{
				{Name: "a", Node: "pi-1", Images: []string{"ghcr.io/example-user/blog:v2"}, Phase: "Pending", Scheduled: true, Containers: []core.ContainerStatus{{Waiting: "ImagePullBackOff"}}},
			}},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: image pull failing on node pi-1",
			wantSignals: []retry.Signal{retry.SignalImagePull},
		},
		{
			name:        "text fallback finds a crash loop",
			in:          retry.Input{Failure: degraded("application health is degraded; Deployment blog: back-off restarting failed container: CrashLoopBackOff")},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: crash loop; no evidence yet whether the node or the release is at fault",
			wantSignals: []retry.Signal{retry.SignalCrashLoop},
		},
		{
			name: "text fallback reads resource messages",
			in: retry.Input{Failure: engine.Failure{
				Deployment: deployment(), Stage: core.StateSyncing, Class: core.FailureVersion, Attempt: 1,
				Sync: &core.SyncFailure{Reason: core.SyncReasonDegraded, Class: core.FailureVersion, Message: "degraded", Resources: []core.ResourceStatus{
					{Group: "apps", Kind: "Deployment", Name: "blog", Message: "Back-off pulling image: ImagePullBackOff"},
				}},
			}},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: image pull failing",
			wantSignals: []retry.Signal{retry.SignalImagePull},
		},
		{
			name: "text fallback ignores resources that are not pods or workloads",
			in: retry.Input{Failure: engine.Failure{
				Deployment: deployment(), Stage: core.StateSyncing, Class: core.FailureVersion, Attempt: 1,
				Sync: &core.SyncFailure{Reason: core.SyncReasonDegraded, Class: core.FailureVersion, Message: "degraded", Resources: []core.ResourceStatus{
					{Kind: "Service", Name: "blog", Message: "pods evicted from the endpoints"},
					{Group: "networking.k8s.io", Kind: "Ingress", Name: "blog", Message: "backend unschedulable"},
					{Group: "batch", Kind: "Job", Name: "report", Message: "CrashLoopBackOff"},
				}},
			}},
			wantVerdict: core.FailureUnknown,
			wantSummary: "unknown: degraded: degraded",
			wantSignals: []retry.Signal{},
		},
		{
			name: "text fallback reads pod, replica set and rollout messages",
			in: retry.Input{Failure: engine.Failure{
				Deployment: deployment(), Stage: core.StateSyncing, Class: core.FailureVersion, Attempt: 1,
				Sync: &core.SyncFailure{Reason: core.SyncReasonDegraded, Class: core.FailureVersion, Message: "degraded", Resources: []core.ResourceStatus{
					{Kind: "Pod", Name: "blog-1", Message: "The node was low on resource: memory. Evicted"},
					{Group: "apps", Kind: "ReplicaSet", Name: "blog-1", Message: "ContainerCreating"},
					{Group: "argoproj.io", Kind: "Rollout", Name: "blog", Message: "readiness probe failed"},
				}},
			}},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: pods evicted; containers stuck creating",
			wantSignals: []retry.Signal{retry.SignalEvicted, retry.SignalContainerCreating, retry.SignalNotReady},
		},
		{
			name:        "text fallback for an invalid image",
			in:          retry.Input{Failure: degraded("InvalidImageName: couldn't parse image reference")},
			wantVerdict: core.FailureVersion,
			wantSummary: "version: image cannot be started; the image cannot be started",
		},
		{
			name:        "text fallback for an unschedulable pod",
			in:          retry.Input{Failure: syncFailure(core.SyncReasonProgressing, core.FailureUnknown, "0/3 nodes are available: Insufficient cpu")},
			wantVerdict: core.FailureTransient,
			wantSummary: "transient: pods cannot be scheduled",
			wantSignals: []retry.Signal{retry.SignalUnschedulable},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := retry.Classify(tt.in)
			if got.Verdict != tt.wantVerdict {
				t.Errorf("verdict = %s, want %s (%+v)", got.Verdict, tt.wantVerdict, got)
			}
			if tt.wantSignals != nil {
				var signals []retry.Signal
				for _, f := range got.Findings {
					for range f.Pods {
						signals = append(signals, f.Signal)
					}
					if f.Pods == 0 {
						signals = append(signals, f.Signal)
					}
				}
				if !slices.Equal(signals, tt.wantSignals) {
					t.Errorf("signals = %v, want %v", signals, tt.wantSignals)
				}
			}
			if tt.wantNodes != nil && !slices.Equal(got.Nodes, tt.wantNodes) {
				t.Errorf("nodes = %v, want %v", got.Nodes, tt.wantNodes)
			}
			if got.Summary != tt.wantSummary {
				t.Errorf("summary = %q, want %q", got.Summary, tt.wantSummary)
			}
			f := tt.in.Failure
			var wantPin string
			var wantReason core.SyncFailureReason
			if f.Retryable() {
				wantPin, wantReason = f.Deployment.PinCommitSHA, f.Sync.Reason
			}
			if got.Digest != f.Deployment.Digest || got.PinCommit != wantPin || got.SyncReason != wantReason || got.PodsInspected != tt.in.PodsInspected {
				t.Errorf("diagnosis = %+v, want digest %q, pin %q, sync reason %q, pods inspected %t", got, f.Deployment.Digest, wantPin, wantReason, tt.in.PodsInspected)
			}
			if tt.wantEvidence != "" && !slices.ContainsFunc(got.Evidence, func(e string) bool { return strings.Contains(e, tt.wantEvidence) }) {
				t.Errorf("evidence = %v, want one containing %q", got.Evidence, tt.wantEvidence)
			}
			if want := max(tt.in.Failure.Attempt, 1); got.Attempt != want {
				t.Errorf("attempt = %d, want %d", got.Attempt, want)
			}
		})
	}
}

func TestClassifyCaps(t *testing.T) {
	t.Parallel()

	var pods []core.PodStatus
	for i := range 30 {
		node := "node-" + string(rune('a'+i%26)) + strings.Repeat("x", i/26)
		pods = append(pods, pod("p", node, digestNew, waiting("ImagePullBackOff"), func(p *core.PodStatus) {
			p.Containers[0].Message = strings.Repeat("é", 500)
		}))
	}
	got := retry.Classify(retry.Input{Failure: degraded(strings.Repeat("x", 2000)), Pods: pods, PodsInspected: true})
	if len(got.Findings) != retry.MaxFindings || len(got.Nodes) != retry.MaxNodes {
		t.Errorf("findings = %d, nodes = %d, want %d and %d", len(got.Findings), len(got.Nodes), retry.MaxFindings, retry.MaxNodes)
	}
	for _, f := range got.Findings {
		if len(f.Detail) > 200 || !strings.HasPrefix(f.Detail, "é") || strings.ContainsRune(f.Detail, '�') {
			t.Errorf("detail is %d bytes, want at most 200 valid ones", len(f.Detail))
		}
	}
	if len([]rune(got.Summary)) > 300 {
		t.Errorf("summary has %d runes", len([]rune(got.Summary)))
	}
	if !got.PodsInspected {
		t.Error("PodsInspected = false")
	}
	if !strings.Contains(got.Summary, "on nodes node-a, node-ax, node-b") || strings.Contains(got.Summary, "node-c") {
		t.Errorf("summary = %q, want at most three nodes", got.Summary)
	}
}
