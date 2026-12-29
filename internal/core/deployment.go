package core

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"time"
)

type DeploymentID int64

type DeploymentNumber int64

func (n DeploymentNumber) Ref() string {
	return "#" + strconv.FormatInt(int64(n), 10)
}

func DeploymentPath(app string, number DeploymentNumber) string {
	return "/apps/" + url.PathEscape(app) + "/deployments/" + strconv.FormatInt(int64(number), 10)
}

func (d Deployment) Path() string {
	return DeploymentPath(d.Target.App, d.Number)
}

type Kind string

const (
	KindDeploy   Kind = "deploy"
	KindRollback Kind = "rollback"
)

func Kinds() []Kind {
	return []Kind{KindDeploy, KindRollback}
}

func (k Kind) Valid() bool {
	return slices.Contains(Kinds(), k)
}

type Source string

const (
	SourceWebhook Source = "webhook"
	SourcePoll    Source = "poll"
	SourceAPI     Source = "api"
	SourceCLI     Source = "cli"
	SourceSystem  Source = "system"
)

func Sources() []Source {
	return []Source{SourceWebhook, SourcePoll, SourceAPI, SourceCLI, SourceSystem}
}

func (s Source) Valid() bool {
	return slices.Contains(Sources(), s)
}

type Deployment struct {
	ID                 DeploymentID
	Number             DeploymentNumber
	Target             Target
	Kind               Kind
	State              State
	Source             Source
	RequestedBy        string
	Commit             Commit
	Change             Change
	Image              ImageRef
	Digest             Digest
	PreviousDigest     Digest
	Images             ImageSet
	PinCommitSHA       string
	GitOpsRepository   string
	ArgoCDRevision     string
	ContentVersion     string
	ParentID           *DeploymentID
	RollbackOfID       *DeploymentID
	SupersededByID     *DeploymentID
	ParentNumber       DeploymentNumber
	RollbackOfNumber   DeploymentNumber
	SupersededByNumber DeploymentNumber
	FailureReason      string
	Migration          bool
	MigrationReason    string
	SkipReason         string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	StartedAt          *time.Time
	FinishedAt         *time.Time
}

func (d Deployment) Validate() error {
	errs := []error{d.Target.Validate(), d.Commit.Validate(), prefixError("change", d.Change.Validate())}
	if !d.Promoted() {
		errs = append(errs, d.Image.Validate())
	}
	if !d.Kind.Valid() {
		errs = append(errs, fmt.Errorf("unknown deployment kind %q", d.Kind))
	}
	if !d.State.Valid() {
		errs = append(errs, fmt.Errorf("%w: %q", ErrUnknownState, d.State))
	}
	if !d.Source.Valid() {
		errs = append(errs, fmt.Errorf("unknown deployment source %q", d.Source))
	}
	if d.Digest != "" {
		errs = append(errs, d.Digest.Validate())
	}
	if d.PreviousDigest != "" {
		errs = append(errs, prefixError("previous digest", d.PreviousDigest.Validate()))
	}
	if len(d.Images) > 0 {
		errs = append(errs, d.Images.Validate())
		if d.Promoted() || d.Digest != d.Images.Digest() {
			errs = append(errs, errors.New("the digest of a deployment with several images must be the digest of the set"))
		}
	}
	if d.PinCommitSHA != "" {
		errs = append(errs, prefixError("pin commit", ValidateCommitSHA(d.PinCommitSHA)))
	}
	if d.ContentVersion != "" {
		errs = append(errs, ValidateContentVersion(d.ContentVersion))
	}
	errs = append(errs, validateMigration(d.Migration, d.MigrationReason))
	switch d.Kind {
	case KindRollback:
		if d.RollbackOfID == nil {
			errs = append(errs, errors.New("rollback deployment must name the deployment it rolls back"))
		}
	case KindDeploy:
		if d.RollbackOfID != nil {
			errs = append(errs, errors.New("only rollback deployments may name a deployment they roll back"))
		}
	}
	return errors.Join(errs...)
}

func (d Deployment) Promoted() bool {
	return d.Image == ImageRef{}
}

func prefixError(prefix string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

func (d Deployment) SameVersion(o Deployment) bool {
	switch {
	case d.Promoted() != o.Promoted():
		return false
	case !d.Promoted():
		return d.Digest == o.Digest
	case d.ContentVersion != "" && o.ContentVersion != "":
		return d.ContentVersion == o.ContentVersion
	}
	return d.Commit.SHA == o.Commit.SHA
}
