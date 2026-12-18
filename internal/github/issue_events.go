package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
)

const (
	issueEventsPerPage = 100
	maxIssueEventPages = 10
)

// BaseChanged reports whether the base branch of a pull request was ever changed, from the events GitHub records for it,
// which nobody can write or remove. A history too long to read counts as changed.
func (r *Repo) BaseChanged(ctx context.Context, number int) (bool, error) {
	for page := 1; page <= maxIssueEventPages; page++ {
		query := url.Values{"per_page": {strconv.Itoa(issueEventsPerPage)}, "page": {strconv.Itoa(page)}}
		var events []struct {
			Event string `json:"event"`
		}
		if err := r.do(ctx, http.MethodGet, r.endpoint("issues", strconv.Itoa(number), "events"), query, nil, &events); err != nil {
			return false, fmt.Errorf("list events of pull request #%d in %s: %w", number, r.FullName(), err)
		}
		for _, e := range events {
			if slices.Contains([]string{"base_ref_changed", "automatic_base_change_succeeded"}, e.Event) {
				return true, nil
			}
		}
		if len(events) < issueEventsPerPage {
			return false, nil
		}
	}
	return true, nil
}
