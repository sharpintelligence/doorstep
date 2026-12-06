package cli

import (
	"errors"
	"fmt"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/engine"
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
