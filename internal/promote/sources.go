package promote

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/argocd"
	"github.com/sharpintelligence/doorstep/internal/core"
)

var ErrUnpromotable = errors.New("the Argo CD Application reads something deploy branch promotions do not cover")

func (s *Service) CheckApplication(ctx context.Context, t core.Target) error {
	app, ok := s.apps[t]
	if !ok {
		return fmt.Errorf("%w: %s is not a promoted app", ErrUnpromotable, t)
	}
	if app.CheckSynced {
		return nil
	}
	sources, err := s.applications.Sources(ctx, t)
	if err != nil {
		return err
	}
	return CheckSources(app, sources)
}

func CheckSources(app App, sources []argocd.Source) error {
	if len(sources) == 0 {
		return fmt.Errorf("%w: it has no sources", ErrUnpromotable)
	}
	refs := map[string]bool{}
	var problems []string
	for i, s := range sources {
		name := fmt.Sprintf("source %d (%s)", i, s.RepoURL)
		switch {
		case s.Repository != app.repository() || s.Chart != "":
			problems = append(problems, name+" is not the GitOps repository "+app.Branch.Repository)
			continue
		case s.TargetRevision != app.Branch.Name():
			problems = append(problems, fmt.Sprintf("%s tracks %q instead of %s", name, s.TargetRevision, app.Branch.Name()))
		}
		if s.Ref != "" {
			refs[s.Ref] = true
		}
		if s.Path == "" && s.Ref == "" {
			problems = append(problems, name+" reads the whole repository")
		}
		if s.Path != "" && !app.Covers(path.Clean(s.Path)) {
			problems = append(problems, fmt.Sprintf("%s reads %s, which promote.paths does not cover", name, s.Path))
		}
	}
	for i, s := range sources {
		for _, file := range s.ValueFiles {
			resolved, ok := valueFile(s, file, refs)
			if !ok || !app.Covers(resolved) {
				problems = append(problems, fmt.Sprintf("source %d reads values file %s, which promote.paths does not cover", i, file))
			}
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%w: %s", ErrUnpromotable, strings.Join(problems, "; "))
	}
	return nil
}

func valueFile(s argocd.Source, file string, refs map[string]bool) (string, bool) {
	if rest, ok := strings.CutPrefix(file, "$"); ok {
		ref, p, found := strings.Cut(rest, "/")
		if !found || !refs[ref] {
			return "", false
		}
		return path.Clean(p), true
	}
	if strings.Contains(file, "://") {
		return "", false
	}
	if path.IsAbs(file) {
		return path.Clean(strings.TrimPrefix(file, "/")), true
	}
	return path.Clean(path.Join(s.Path, file)), true
}
