package core

import (
	"errors"
	"strings"
)

var ErrStateConflict = errors.New("deployment state conflict")

type Lineage struct {
	Digest           Digest
	PreviousDigest   Digest
	GitOpsRepository string
	PinCommitSHA     string
	ArgoCDRevision   string
	ContentVersion   string
	Images           ImageSet
}

func (l Lineage) IsZero() bool {
	return l.Digest == "" && l.PreviousDigest == "" && l.GitOpsRepository == "" && l.PinCommitSHA == "" &&
		l.ArgoCDRevision == "" && l.ContentVersion == "" && len(l.Images) == 0
}

func (l Lineage) WithImages(images ImageSet) Lineage {
	if len(images) > 0 {
		l.Digest, l.Images = images.Digest(), images
	}
	return l
}

func (l Lineage) Validate() error {
	var errs []error
	if l.Digest != "" {
		errs = append(errs, l.Digest.Validate())
	}
	if l.PreviousDigest != "" {
		errs = append(errs, prefixError("previous digest", l.PreviousDigest.Validate()))
	}
	if l.GitOpsRepository != "" && strings.TrimSpace(l.GitOpsRepository) == "" {
		errs = append(errs, errors.New("gitops repository must not be blank"))
	}
	if l.PinCommitSHA != "" {
		errs = append(errs, prefixError("pin commit", ValidateCommitSHA(l.PinCommitSHA)))
	}
	if l.ArgoCDRevision != "" && strings.TrimSpace(l.ArgoCDRevision) == "" {
		errs = append(errs, errors.New("argo cd revision must not be blank"))
	}
	if l.ContentVersion != "" {
		errs = append(errs, ValidateContentVersion(l.ContentVersion))
	}
	if len(l.Images) > 0 {
		errs = append(errs, l.Images.Validate())
		if l.Digest != l.Images.Digest() {
			errs = append(errs, errors.New("the digest recorded with several images must be the digest of the set"))
		}
	}
	return errors.Join(errs...)
}

func TerminalStates() []State {
	return []State{StateSucceeded, StateFailed, StateCancelled, StateSuperseded, StateSkipped}
}
