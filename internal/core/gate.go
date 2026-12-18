package core

import (
	"encoding/json"
	"slices"
	"time"
)

type GateStatus string

const (
	GatePending      GateStatus = "pending"
	GatePassed       GateStatus = "passed"
	GateFailed       GateStatus = "failed"
	GateSkipped      GateStatus = "skipped"
	GateNotEvaluated GateStatus = "not_evaluated"
)

type GatePostOutcome string

const (
	GatePostAccepted GatePostOutcome = "accepted"
	GatePostRefused  GatePostOutcome = "refused"
)

func GateStatuses() []GateStatus {
	return []GateStatus{GatePending, GatePassed, GateFailed, GateSkipped, GateNotEvaluated}
}

func (s GateStatus) Valid() bool {
	return slices.Contains(GateStatuses(), s)
}

func (s GateStatus) Terminal() bool {
	return s == GatePassed || s == GateFailed || s == GateSkipped || s == GateNotEvaluated
}

type PendingGates struct {
	Deployment Deployment
	Results    []GateResult
}

type GateResult struct {
	DeploymentID DeploymentID
	Name         string
	Type         string
	Phase        GatePhase
	Status       GateStatus
	Message      string
	Evidence     json.RawMessage
	FailureClass FailureClass
	StartedAt    time.Time
	FinishedAt   *time.Time
	UpdatedAt    time.Time
}
