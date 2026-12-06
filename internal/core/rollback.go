package core

import (
	"errors"
	"fmt"
	"strconv"
)

var (
	ErrNoRollbackTarget   = errors.New("no deployment to roll back to")
	ErrRollbackInProgress = errors.New("a rollback is already in progress")
	ErrInvalidRollback    = errors.New("invalid rollback")
)

type RollbackInProgressError struct {
	Deployment Deployment
}

func (e *RollbackInProgressError) Error() string {
	return "rollback " + strconv.FormatInt(int64(e.Deployment.ID), 10) + " of " + e.Deployment.Target.String() +
		" is already " + string(e.Deployment.State)
}

func (e *RollbackInProgressError) Is(target error) bool {
	return target == ErrRollbackInProgress
}

type Version struct {
	Digest    Digest
	CommitSHA string
}

func (v Version) Validate() error {
	if v.Digest == "" {
		if v.CommitSHA != "" {
			return errors.New("a version with a commit needs a digest")
		}
		return nil
	}
	if err := v.Digest.Validate(); err != nil {
		return err
	}
	if v.CommitSHA != "" {
		return ValidateCommitSHA(v.CommitSHA)
	}
	return nil
}

func (v Version) Matches(d Deployment) bool {
	return v.Digest != "" && d.Digest == v.Digest && (v.CommitSHA == "" || d.Commit.SHA == v.CommitSHA)
}

func (v Version) String() string {
	if v.CommitSHA == "" {
		return string(v.Digest)
	}
	return fmt.Sprintf("%s at commit %s", v.Digest, v.CommitSHA)
}
