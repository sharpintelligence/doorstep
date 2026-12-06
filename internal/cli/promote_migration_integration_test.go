package cli

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const promotedMigrationConfig = promotedAutoRollbackConfig + `    migrations:
      paths: [kubernetes/apps/ntfy/Chart.lock]
`

func TestEngineFlagsPromotedUpgradesThatAreNotSafelyReversible(t *testing.T) {
	t.Parallel()

	f := newEngineFixture(t)
	onboarded := f.homelab.Commit("main", "add ntfy", map[string]string{
		"kubernetes/apps/ntfy/Chart.yaml":  "version: 1.0.0\n",
		"kubernetes/apps/ntfy/Chart.lock":  "digest: one\n",
		"kubernetes/apps/ntfy/values.yaml": "replicas: 1\n",
	})
	f.argo.Set(ntfyApplication("main", onboarded))
	s := startEngineServeWith(t, f, promotedMigrationConfig)
	awaitBranch(t, f.homelab, "deploy/ntfy")
	f.argo.Set(ntfyApplication("deploy/ntfy", onboarded))
	followCtx, stopFollowing := context.WithCancel(t.Context())
	defer stopFollowing()
	followDeployBranch(followCtx, f, "deploy/ntfy")

	first := s.promoteThroughGate(f.homelab.Commit("main", "bump ntfy to 1.1.0", map[string]string{"kubernetes/apps/ntfy/Chart.yaml": "version: 1.1.0\n"}), "passed")
	if first.State != core.StateSucceeded || !first.Migration || first.MigrationReason != "no earlier deploy from example-user/homelab to compare changed files with" {
		t.Fatalf("first promotion = %s migration %v %q, want succeeded and flagged for want of a baseline", first.State, first.Migration, first.MigrationReason)
	}

	f.homelab.Commit("main", "upgrade grafana CRDs\n\nDoorstep-Migration: true", map[string]string{
		"kubernetes/apps/grafana/Chart.lock":    "digest: two\n",
		"kubernetes/apps/ntfy-extra/Chart.lock": "digest: two\n",
	})
	second := s.promoteThroughGate(f.homelab.Commit("main", "scale ntfy", map[string]string{"kubernetes/apps/ntfy/values.yaml": "replicas: 2\n"}), "passed")
	if second.State != core.StateSucceeded || second.Migration || second.MigrationReason != "" {
		t.Fatalf("second promotion = %s migration %v %q, want succeeded and unflagged by another app's trailer", second.State, second.Migration, second.MigrationReason)
	}

	upgrade := f.homelab.Commit("main", "bump ntfy chart to 2.0.0\n\nDoorstep-Migration: true", map[string]string{
		"kubernetes/apps/ntfy/Chart.yaml": "version: 2.0.0\n",
		"kubernetes/apps/ntfy/Chart.lock": "digest: three\n",
	})
	third := s.promoteThroughGate(upgrade, "failed")
	wantReason := "changed kubernetes/apps/ntfy/Chart.lock; trailer Doorstep-Migration in " + upgrade[:7]
	if third.State != core.StateFailed || !third.Migration || third.MigrationReason != wantReason {
		t.Fatalf("upgrade = %s migration %v %q, want failed and flagged %q", third.State, third.Migration, third.MigrationReason, wantReason)
	}
	if !strings.Contains(third.FailureReason, "automatic rollback withheld: release flagged as not safely reversible") {
		t.Errorf("failure reason = %q, want the withheld automatic rollback", third.FailureReason)
	}
	if page, err := s.store.ListDeployments(t.Context(), store.DeploymentFilter{App: "ntfy", Kinds: []core.Kind{core.KindRollback}}); err != nil || len(page.Items) != 0 {
		t.Fatalf("rollbacks after a withheld automatic rollback = %+v, %v", page.Items, err)
	}

	deployer := s.token(core.RoleDeployer)
	id := strconv.FormatInt(int64(third.ID), 10)
	code, _, stderr := s.cli(deployer, "rollback", "ntfy")
	if code != 1 || !strings.Contains(stderr, "crosses releases flagged as not safely reversible: deployment "+id+" ("+wantReason+")") {
		t.Fatalf("unconfirmed rollback: exit %d, stderr %q", code, stderr)
	}
	code, stdout, stderr := s.cli(deployer, "rollback", "ntfy", "--confirm-migration-rollback")
	if code != 0 || !strings.Contains(stdout, "confirmed rollback across deployment "+id+", flagged as not safely reversible") {
		t.Fatalf("confirmed rollback: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	rb := s.awaitState(s.rollbackOfApp("ntfy", third.ID).ID, core.StateSucceeded, core.StateFailed)
	if rb.State != core.StateSucceeded || rb.Commit != second.Commit || !rb.Migration || rb.MigrationReason != "rolls back across deployment "+id {
		t.Fatalf("rollback = %s to %s migration %v %q, want succeeded back to %s and flagged\n%s", rb.State, rb.Commit.SHA, rb.Migration, rb.MigrationReason, second.Commit.SHA, s.stderr.String())
	}
	if tree, _ := f.homelab.Tree("deploy/ntfy"); tree["kubernetes/apps/ntfy/Chart.lock"] != "digest: one\n" || tree["kubernetes/apps/ntfy/values.yaml"] != "replicas: 2\n" {
		t.Errorf("deploy/ntfy tree after the rollback = %v", tree)
	}
	s.stop()
}
