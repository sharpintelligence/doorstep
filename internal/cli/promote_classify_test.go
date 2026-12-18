package cli

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/engine"
	"github.com/sharpintelligence/doorstep/internal/github"
	"github.com/sharpintelligence/doorstep/internal/promote"
)

func TestClassifyPromoteErrorMakesTooManyFilesPermanent(t *testing.T) {
	t.Parallel()

	err := classifyPromoteError(fmt.Errorf("read content: %w", promote.ErrTooManyFiles))
	if !errors.Is(err, engine.ErrPermanent) || !errors.Is(err, promote.ErrTooManyFiles) {
		t.Errorf("classifyPromoteError() = %v, want a permanent error naming the file limit", err)
	}
	if err := classifyPromoteError(errors.New("github is down")); errors.Is(err, engine.ErrPermanent) {
		t.Errorf("classifyPromoteError(transient) = %v, want it left transient", err)
	}
}

func TestRateLimitsStayTransient(t *testing.T) {
	t.Parallel()

	limited := fmt.Errorf("read deploy branches: %w: requests to installation 7 wait until 2026-12-11T13:00:00Z: %w", github.ErrRateLimited,
		&github.APIError{StatusCode: http.StatusForbidden, Message: "API rate limit exceeded for installation ID 7.", RateLimitExhausted: true})
	for name, classify := range map[string]func(error) error{
		"promote": classifyPromoteError,
		"pin":     classifyPinError,
		"staging": classifyStagingError,
	} {
		if err := classify(limited); errors.Is(err, engine.ErrPermanent) || errors.Is(err, engine.ErrNeedsAttention) {
			t.Errorf("classify %s error = %v, want a transient error that is retried", name, err)
		}
	}
}
