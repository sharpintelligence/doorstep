package githubtest

import (
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type Permissions map[string]string

func DefaultPermissions() Permissions {
	return Permissions{
		"checks":        "read",
		"contents":      "write",
		"deployments":   "write",
		"metadata":      "read",
		"pull_requests": "write",
		"statuses":      "write",
	}
}

type Mint struct {
	InstallationID int64
	Repositories   []string
	Permissions    Permissions
}

func (s *Server) SetPermissions(installationID int64, permissions Permissions) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if inst, ok := s.installations[installationID]; ok {
		inst.permissions = maps.Clone(permissions)
	}
}

func (s *Server) Mints() []Mint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.mints)
}

func (s *Server) CheckMints(tb testing.TB, want ...Mint) {
	tb.Helper()
	if got := s.Mints(); !reflect.DeepEqual(got, want) {
		tb.Errorf("token mints = %+v, want %+v", got, want)
	}
}

func (s *Server) RejectRepositoryNames(reject bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejectRepositoryNames = reject
}

type mintRequest struct {
	Repositories []string    `json:"repositories"`
	Permissions  Permissions `json:"permissions"`
}

func decodeMintRequest(r *http.Request) (mintRequest, error) {
	var req mintRequest
	if r.ContentLength == 0 {
		return req, nil
	}
	err := json.NewDecoder(r.Body).Decode(&req)
	return req, err
}

func (s *Server) checkMintLocked(id int64, inst *installation, req mintRequest) (string, bool) {
	for name, level := range req.Permissions {
		if !covers(inst.permissions[name], level) {
			return "The permissions requested are not granted to this installation.", false
		}
	}
	for _, name := range req.Repositories {
		if s.rejectRepositoryNames || s.repos[repoKey(inst.account, name)] != id {
			return "There is at least one repository that does not exist or is not accessible to the parent installation.", false
		}
	}
	return "", true
}

func covers(granted, wanted string) bool {
	rank := map[string]int{"read": 1, "write": 2, "admin": 3}
	return rank[wanted] > 0 && rank[granted] >= rank[wanted]
}

func (g grant) allows(r *http.Request) (int, string, bool) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/repos/")
	if !ok {
		return 0, "", true
	}
	segments := strings.Split(rest, "/")
	if len(segments) < 3 {
		return 0, "", true
	}
	if g.repositories != nil && !slices.ContainsFunc(g.repositories, func(name string) bool { return strings.EqualFold(name, segments[1]) }) {
		return http.StatusNotFound, "Not Found", false
	}
	name := requiredPermission(segments[2:])
	if name == "" {
		if placeholderRoute(segments[2]) {
			return 0, "", true
		}
		return http.StatusForbidden, "githubtest: no permission is known for " + r.URL.Path, false
	}
	level := "write"
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		level = "read"
	}
	if !covers(g.permissions[name], level) {
		return http.StatusForbidden, "Resource not accessible by integration", false
	}
	return 0, "", true
}

func placeholderRoute(segment string) bool {
	switch segment {
	case "ping", "redirect", "slow", "thing", "whoami", "widgets":
		return true
	}
	return false
}

func requiredPermission(segments []string) string {
	switch segments[0] {
	case "activity", "contents", "git", "branches", "compare", "merges":
		return "contents"
	case "commits":
		if len(segments) < 3 {
			return "contents"
		}
		switch segments[2] {
		case "pulls":
			return "pull_requests"
		case "check-runs", "check-suites":
			return "checks"
		case "status", "statuses":
			return "statuses"
		}
		return "contents"
	case "issues":
		return "pull_requests"
	case "pulls":
		if len(segments) >= 3 && segments[2] == "merge" {
			return "contents"
		}
		return "pull_requests"
	case "statuses":
		return "statuses"
	case "deployments":
		return "deployments"
	case "check-runs", "check-suites":
		return "checks"
	}
	return ""
}
