package web

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
)

var flagChipCall = regexp.MustCompile(`flagChip "([^"]+)"`)

func roles() []role {
	return []role{roleOK, roleFail, roleRun, roleWait, roleNeutral, roleLock, roleSkip}
}

func icons() []icon {
	return []icon{iconCheck, iconX, iconClock, iconArc, iconBan, iconUp, iconSkip, iconLock, iconAlert, iconRetry, iconUser}
}

func chipHTML(r role, i icon, word string) string {
	return `<span class="chip chip-` + string(r) + `"><svg class="icon" aria-hidden="true" focusable="false"><use href="#icon-` + string(i) + `"/></svg>` + word + `</span>`
}

func templateFlags(t *testing.T) []string {
	t.Helper()
	entries, err := templateFS.ReadDir("templates")
	if err != nil {
		t.Fatalf("read templates: %v", err)
	}
	var flags []string
	for _, e := range entries {
		data, err := templateFS.ReadFile("templates/" + e.Name())
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		for _, m := range flagChipCall.FindAllStringSubmatch(string(data), -1) {
			if !slices.Contains(flags, m[1]) {
				flags = append(flags, m[1])
			}
		}
	}
	if len(flags) < 5 {
		t.Fatalf("found only flags %v in the templates", flags)
	}
	return flags
}

func TestEveryStatusMapsToARole(t *testing.T) {
	t.Parallel()

	sprite, err := templateFS.ReadFile("templates/chips.html")
	if err != nil {
		t.Fatalf("read chips.html: %v", err)
	}
	looks := map[string]look{}
	for _, s := range core.States() {
		looks["state "+string(s)] = stateLook(s)
	}
	for _, s := range core.GateStatuses() {
		looks["gate "+string(s)] = gateLook(s)
	}
	for _, c := range []core.FailureClass{core.FailureTransient, core.FailureVersion, core.FailureConfiguration, core.FailureUnknown} {
		looks["verdict "+string(c)] = verdictLook(c)
	}
	for _, f := range templateFlags(t) {
		looks["flag "+f] = flagLook(f)
	}
	for _, p := range []core.Priority{core.PriorityUrgent, core.PriorityRollback} {
		looks["priority "+p.String()] = priorityLook(p)
	}
	for _, r := range core.Roles() {
		c := roleChip(r)
		looks["role "+string(r)] = look{c.Role, c.Icon}
	}
	for name, l := range looks {
		if !slices.Contains(roles(), l.role) {
			t.Errorf("%s maps to role %q; give it one of %v", name, l.role, roles())
		}
		if !slices.Contains(icons(), l.icon) {
			t.Errorf("%s maps to icon %q; give it one of %v", name, l.icon, icons())
		}
	}
	for _, i := range icons() {
		if !strings.Contains(string(sprite), `<symbol id="icon-`+string(i)+`" `) {
			t.Errorf("icon %q has no symbol in the sprite", i)
		}
	}
}

func TestPriorityChips(t *testing.T) {
	t.Parallel()

	tests := []struct {
		priority core.Priority
		want     *chip
	}{
		{core.PriorityNormal, nil},
		{core.PriorityUrgent, &chip{Role: roleWait, Icon: iconAlert, Word: "urgent"}},
		{core.PriorityRollback, &chip{Role: roleWait, Icon: iconAlert, Word: "rollback"}},
		{core.Priority(150), nil},
	}
	for _, tt := range tests {
		got := priorityChip(tt.priority)
		if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
			t.Errorf("priorityChip(%v) = %+v, want %+v", tt.priority, got, tt.want)
		}
	}
}

func TestChipLooks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		got  chip
		want chip
	}{
		{stateChip(core.StateQueued), chip{Role: roleWait, Icon: iconClock, Word: "queued"}},
		{stateChip(core.StateResolving), chip{Role: roleRun, Icon: iconArc, Word: "resolving"}},
		{stateChip(core.StatePinning), chip{Role: roleRun, Icon: iconArc, Word: "pinning"}},
		{stateChip(core.StateSyncing), chip{Role: roleRun, Icon: iconArc, Word: "syncing"}},
		{stateChip(core.StateVerifying), chip{Role: roleRun, Icon: iconArc, Word: "verifying"}},
		{stateChip(core.StateSucceeded), chip{Role: roleOK, Icon: iconCheck, Word: "succeeded"}},
		{stateChip(core.StateFailed), chip{Role: roleFail, Icon: iconX, Word: "failed"}},
		{stateChip(core.StateCancelled), chip{Role: roleNeutral, Icon: iconBan, Word: "cancelled"}},
		{stateChip(core.StateSuperseded), chip{Role: roleNeutral, Icon: iconUp, Word: "superseded"}},
		{stateChip(core.StateSkipped), chip{Role: roleSkip, Icon: iconSkip, Word: "skipped"}},
		{stateChip("unheard-of"), chip{Role: roleNeutral, Icon: iconAlert, Word: "unheard-of"}},
		{gateChip(core.GatePending), chip{Role: roleWait, Icon: iconClock, Word: "pending"}},
		{gateChip(core.GatePassed), chip{Role: roleOK, Icon: iconCheck, Word: "passed"}},
		{gateChip(core.GateFailed), chip{Role: roleFail, Icon: iconX, Word: "failed"}},
		{gateChip(core.GateSkipped), chip{Role: roleSkip, Icon: iconSkip, Word: "skipped"}},
		{gateChip(core.GateNotEvaluated), chip{Role: roleNeutral, Icon: iconBan, Word: "not evaluated"}},
		{verdictChip("version"), chip{Role: roleFail, Icon: iconX, Word: "version"}},
		{verdictChip("configuration"), chip{Role: roleWait, Icon: iconAlert, Word: "configuration"}},
		{verdictChip("transient"), chip{Role: roleRun, Icon: iconRetry, Word: "transient"}},
		{verdictChip("Transient"), chip{Role: roleRun, Icon: iconRetry, Word: "Transient"}},
		{verdictChip("unknown"), chip{Role: roleNeutral, Icon: iconAlert, Word: "unknown"}},
		{verdictChip("<script>"), chip{Role: roleNeutral, Icon: iconAlert, Word: "<script>"}},
		{flagChip("frozen"), chip{Role: roleLock, Icon: iconLock, Word: "frozen"}},
		{flagChip("locked"), chip{Role: roleLock, Icon: iconLock, Word: "locked"}},
		{flagChip("not safely reversible"), chip{Role: roleWait, Icon: iconAlert, Word: "not safely reversible"}},
		{flagChip("in flight"), chip{Role: roleRun, Icon: iconArc, Word: "in flight"}},
		{flagChip("retry"), chip{Role: roleRun, Icon: iconRetry, Word: "retry"}},
		{flagChip("rollback eligible"), chip{Role: roleFail, Icon: iconAlert, Word: "rollback eligible"}},
		{flagChip("active"), chip{Role: roleOK, Icon: iconCheck, Word: "active"}},
		{flagChip("revoked"), chip{Role: roleNeutral, Icon: iconBan, Word: "revoked"}},
		{flagChip("expired"), chip{Role: roleNeutral, Icon: iconClock, Word: "expired"}},
		{roleChip(core.RoleAdmin), chip{Role: roleNeutral, Icon: iconUser, Word: "admin"}},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("chip %q = %+v, want %+v", tt.want.Word, tt.got, tt.want)
		}
	}
}
