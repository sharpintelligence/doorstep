package cli

import (
	"github.com/sharpintelligence/doorstep/internal/api"
	"github.com/sharpintelligence/doorstep/internal/delegatedmerge"
	"github.com/sharpintelligence/doorstep/internal/intake"
)

func (d *serveDeps) buildDelegatedMerges() (api.DelegatedMerges, error) {
	if d.catalog.DelegatedMerge == nil || d.githubApp == nil {
		return nil, nil
	}
	return delegatedmerge.New(delegatedmerge.Options{
		Catalog: d.catalog,
		GitHub:  d.githubApp,
		Checks:  intake.LiveChecks{Source: intake.GitHub{Clients: d.githubApp}},
		Audit:   d.store,
		Tokens:  d.store,
		Logger:  d.logger,
	})
}
