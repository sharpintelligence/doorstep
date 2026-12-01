package deployable

import (
	"path"
	"strconv"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	maxListedPaths = 3
	builtinSummary = "all docs or repository files (Markdown, docs/, licence, .gitignore)"
	customSummary  = "all matching the app's ignore_paths"
	unknownRunning = "No code changes since the running version."
)

func Reason(baseline core.DeploymentID, paths []string, builtin bool) string {
	first := runningSentence(&baseline)
	n := len(paths)
	if n > 0 && n <= maxListedPaths {
		for _, shorten := range []bool{false, true} {
			reason := first + " " + filesChanged(n) + ": " + listPaths(paths, shorten) + "."
			if len([]rune(reason)) <= core.MaxSkipReasonLength {
				return core.CleanSkipReason(reason)
			}
		}
	}
	summary := customSummary
	if builtin {
		summary = builtinSummary
	}
	return core.CleanSkipReason(first + " " + filesChanged(n) + ", " + summary + ".")
}

func LegacyReason(baseline *core.DeploymentID, files int) string {
	reason := runningSentence(baseline)
	if files > 0 {
		reason += " " + filesChanged(files) + "."
	}
	return core.CleanSkipReason(reason)
}

func runningSentence(baseline *core.DeploymentID) string {
	if baseline == nil || *baseline <= 0 {
		return unknownRunning
	}
	return "No code changes since #" + strconv.FormatInt(int64(*baseline), 10) + ", which is already running."
}

func filesChanged(n int) string {
	if n == 1 {
		return "1 file changed"
	}
	return strconv.Itoa(n) + " files changed"
}

func listPaths(paths []string, shorten bool) string {
	listed := make([]string, len(paths))
	for i, p := range paths {
		if shorten && strings.Contains(p, "/") {
			p = ".../" + path.Base(p)
		}
		listed[i] = p
	}
	return strings.Join(listed, ", ")
}
