package argocd

import (
	"slices"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
)

var (
	repositoryOperations = []string{"failed to list refs", "git fetch", "helm dependency build", "helm repo add"}
	networkFailures      = []string{
		"connection timed out",
		"i/o timeout",
		"no route to host",
		"network is unreachable",
		"server misbehaving",
		"temporary failure in name resolution",
		"tls handshake timeout",
		"failed timeout after",
	}
)

func repositoryUnreachable(message string) bool {
	lower := strings.ToLower(message)
	mentions := func(phrase string) bool { return strings.Contains(lower, phrase) }
	return slices.ContainsFunc(repositoryOperations, mentions) && slices.ContainsFunc(networkFailures, mentions)
}

func unreachableRepository(errorCondition *condition, status core.SyncStatus) string {
	switch {
	case errorCondition != nil && repositoryUnreachable(errorCondition.Message):
		return errorCondition.Type + ": " + errorCondition.Message
	case status.OperationPhase == core.OperationError && repositoryUnreachable(status.OperationMessage):
		return "sync operation errored: " + status.OperationMessage
	}
	return ""
}
