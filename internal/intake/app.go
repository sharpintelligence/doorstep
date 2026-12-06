package intake

import (
	"errors"
	"fmt"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/pathglob"
	"github.com/sharpintelligence/doorstep/internal/promote"
)

type App struct {
	Target          core.Target
	Repository      string
	Branch          string
	RequiredChecks  []string
	ImageRepository string
	Migrations      *MigrationPolicy
	IgnorePaths     []string
	Promoted        bool
	PromotePaths    []string
}

func (a App) Validate() error {
	errs := []error{a.Target.Validate()}
	if _, _, err := splitRepository(a.Repository); err != nil {
		errs = append(errs, err)
	}
	if strings.TrimSpace(a.Branch) == "" {
		errs = append(errs, errors.New("branch must not be empty"))
	}
	switch {
	case a.Promoted && a.ImageRepository != "":
		errs = append(errs, errors.New("a promoted app has no image repository"))
	case a.Promoted && len(a.PromotePaths) == 0:
		errs = append(errs, errors.New("a promoted app needs its promote paths"))
	case !a.Promoted && len(a.PromotePaths) > 0:
		errs = append(errs, errors.New("only a promoted app has promote paths"))
	case !a.Promoted && strings.TrimSpace(a.ImageRepository) == "":
		errs = append(errs, errors.New("image repository must not be empty"))
	}
	for i, name := range a.RequiredChecks {
		if strings.TrimSpace(name) == "" {
			errs = append(errs, fmt.Errorf("required check %d must not be empty", i))
		}
	}
	if a.Migrations != nil {
		errs = append(errs, a.Migrations.validate())
	}
	for i, p := range a.IgnorePaths {
		if err := pathglob.Validate(p); err != nil {
			errs = append(errs, fmt.Errorf("ignore path %d: %w", i, err))
		}
	}
	return errors.Join(errs...)
}

func (a App) content() promote.App {
	return promote.App{Paths: a.PromotePaths, IgnorePaths: a.IgnorePaths}
}

func (a App) runs(path string) bool {
	return !a.Promoted || a.content().Covers(path)
}

func (a App) changes(path string) bool {
	return !a.Promoted || a.content().Counts(path)
}

func (a App) matches(repository, branch string) bool {
	return strings.EqualFold(a.Repository, repository) && a.Branch == branch
}

func (a App) deployment(c core.TrackedCommit, flag MigrationFlag) core.Deployment {
	d := core.Deployment{
		Target:          a.Target,
		Kind:            core.KindDeploy,
		Source:          c.Source,
		RequestedBy:     c.PushedBy,
		Commit:          c.Commit,
		Image:           core.ImageRef{Repository: a.ImageRepository, Tag: c.Commit.SHA},
		Migration:       flag.Flagged,
		MigrationReason: flag.Reason,
	}
	if a.Promoted {
		d.Image = core.ImageRef{}
	}
	return d
}

func splitRepository(repository string) (owner, name string, err error) {
	owner, name, ok := github.SplitRepository(repository)
	if !ok {
		return "", "", fmt.Errorf("repository %q must be owner/name", repository)
	}
	return owner, name, nil
}
