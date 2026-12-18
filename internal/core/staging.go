package core

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	StagingNonceEventKey      = "staging_nonce"
	StagingRepositoryEventKey = "staging_repository"
	StagingBranchEventKey     = "staging_branch"
	StagingNonceLength        = 6
	stagingInfix              = "-stage-"
	stagingIDDigits           = 12
	maxStagingName            = 63
	MaxStagingAppNameLen      = maxStagingName - len(stagingInfix) - stagingIDDigits - 1 - StagingNonceLength
)

var ErrInvalidStagingRun = errors.New("invalid staging run")

type StagingLocation struct {
	Repository string
	Branch     string
}

func (l StagingLocation) IsZero() bool {
	return l == StagingLocation{}
}

type StagingRun struct {
	App        string
	Deployment DeploymentID
	Nonce      string
	Location   StagingLocation
}

func NewStagingRun(app string, id DeploymentID) (StagingRun, error) {
	raw := make([]byte, StagingNonceLength/2)
	if _, err := rand.Read(raw); err != nil {
		return StagingRun{}, fmt.Errorf("generate staging nonce: %w", err)
	}
	run := StagingRun{App: app, Deployment: id, Nonce: hex.EncodeToString(raw)}
	return run, run.Validate()
}

func (r StagingRun) Environment() string {
	return r.App + stagingInfix + strconv.FormatInt(int64(r.Deployment), 10) + "-" + r.Nonce
}

func (r StagingRun) Validate() error {
	switch {
	case !stagingAppName(r.App):
		return fmt.Errorf("%w: app %q is not a DNS label", ErrInvalidStagingRun, r.App)
	case r.Deployment <= 0:
		return fmt.Errorf("%w: deployment id %d is not positive", ErrInvalidStagingRun, r.Deployment)
	case !validStagingNonce(r.Nonce):
		return fmt.Errorf("%w: nonce %q is not %d lowercase hex characters", ErrInvalidStagingRun, r.Nonce, StagingNonceLength)
	case len(r.Environment()) > maxStagingName:
		return fmt.Errorf("%w: environment name %s is longer than %d characters", ErrInvalidStagingRun, r.Environment(), maxStagingName)
	}
	return nil
}

func ParseStagingEnvironment(app, name string) (StagingRun, error) {
	rest, ok := strings.CutPrefix(name, app+stagingInfix)
	if !ok {
		return StagingRun{}, fmt.Errorf("%w: %q is not a staging environment of app %s", ErrInvalidStagingRun, name, app)
	}
	digits, nonce, ok := strings.Cut(rest, "-")
	if !ok || digits == "" || digits[0] == '0' || strings.TrimLeft(digits, "0123456789") != "" {
		return StagingRun{}, fmt.Errorf("%w: %q has no deployment id", ErrInvalidStagingRun, name)
	}
	id, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return StagingRun{}, fmt.Errorf("%w: %q: %w", ErrInvalidStagingRun, name, err)
	}
	run := StagingRun{App: app, Deployment: DeploymentID(id), Nonce: nonce}
	return run, run.Validate()
}

func stagingAppName(s string) bool {
	if s == "" || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

func validStagingNonce(s string) bool {
	if len(s) != StagingNonceLength {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
