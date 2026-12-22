package web

import (
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
)

type role string

const (
	roleOK      role = "ok"
	roleFail    role = "fail"
	roleRun     role = "run"
	roleWait    role = "wait"
	roleNeutral role = "neutral"
	roleLock    role = "lock"
	roleSkip    role = "skip"
)

type icon string

const (
	iconCheck icon = "check"
	iconX     icon = "x"
	iconClock icon = "clock"
	iconArc   icon = "arc"
	iconBan   icon = "ban"
	iconUp    icon = "up"
	iconSkip  icon = "skip"
	iconLock  icon = "lock"
	iconAlert icon = "alert"
	iconRetry icon = "retry"
	iconUser  icon = "user"
)

type chip struct {
	Role role
	Icon icon
	Word string
}

type look struct {
	role role
	icon icon
}

func newChip(word string, l look) chip {
	if l.role == "" {
		l = look{roleNeutral, iconAlert}
	}
	return chip{Role: l.role, Icon: l.icon, Word: word}
}

func stateChip(s core.State) chip {
	return newChip(string(s), stateLook(s))
}

func gateChip(s core.GateStatus) chip {
	return newChip(gateWord(s), gateLook(s))
}

func gateWord(s core.GateStatus) string {
	return strings.ReplaceAll(string(s), "_", " ")
}

func verdictChip(verdict string) chip {
	return newChip(verdict, verdictLook(core.FailureClass(strings.ToLower(verdict))))
}

func flagChip(flag string) chip {
	return newChip(flag, flagLook(flag))
}

func priorityChip(p core.Priority) *chip {
	l := priorityLook(p)
	if l.role == "" {
		return nil
	}
	c := newChip(p.String(), l)
	return &c
}

func roleChip(r core.Role) chip {
	return newChip(string(r), look{roleNeutral, iconUser})
}

func stateLook(s core.State) look {
	switch s {
	case core.StateQueued:
		return look{roleWait, iconClock}
	case core.StateResolving, core.StateStaging, core.StatePinning, core.StateSyncing, core.StateVerifying:
		return look{roleRun, iconArc}
	case core.StateSucceeded:
		return look{roleOK, iconCheck}
	case core.StateFailed:
		return look{roleFail, iconX}
	case core.StateCancelled:
		return look{roleNeutral, iconBan}
	case core.StateSuperseded:
		return look{roleNeutral, iconUp}
	case core.StateSkipped:
		return look{roleSkip, iconSkip}
	}
	return look{}
}

func gateLook(s core.GateStatus) look {
	switch s {
	case core.GatePending:
		return look{roleWait, iconClock}
	case core.GatePassed:
		return look{roleOK, iconCheck}
	case core.GateFailed:
		return look{roleFail, iconX}
	case core.GateSkipped:
		return look{roleSkip, iconSkip}
	case core.GateNotEvaluated:
		return look{roleNeutral, iconBan}
	}
	return look{}
}

func verdictLook(c core.FailureClass) look {
	switch c {
	case core.FailureVersion:
		return look{roleFail, iconX}
	case core.FailureConfiguration:
		return look{roleWait, iconAlert}
	case core.FailureTransient:
		return look{roleRun, iconRetry}
	case core.FailureUnknown:
		return look{roleNeutral, iconAlert}
	}
	return look{}
}

func priorityLook(p core.Priority) look {
	switch p {
	case core.PriorityUrgent, core.PriorityRollback:
		return look{roleWait, iconAlert}
	case core.PriorityNormal:
	}
	return look{}
}

func flagLook(flag string) look {
	switch flag {
	case "frozen", "locked":
		return look{roleLock, iconLock}
	case "not safely reversible":
		return look{roleWait, iconAlert}
	case "in flight":
		return look{roleRun, iconArc}
	case "retry":
		return look{roleRun, iconRetry}
	case "rollback eligible":
		return look{roleFail, iconAlert}
	case "active":
		return look{roleOK, iconCheck}
	case "revoked":
		return look{roleNeutral, iconBan}
	case "expired":
		return look{roleNeutral, iconClock}
	case "shadowed by configuration":
		return look{roleNeutral, iconBan}
	case "no valid hash":
		return look{roleWait, iconAlert}
	}
	return look{}
}
