package deployable_test

import (
	"context"
	"errors"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/deployable"
	"github.com/sharpintelligence/doorstep/internal/github"
)

func TestMemoizeReusesSuccessfulComparisons(t *testing.T) {
	t.Parallel()

	calls := 0
	fail := true
	compare := deployable.Memoize(func(_ context.Context, _, _, head string) (github.FileComparison, error) {
		calls++
		if head == "bad" && fail {
			return github.FileComparison{}, errors.New("github down")
		}
		return github.FileComparison{Status: github.ComparisonAhead, Files: []github.ChangedFile{{Path: head + ".md"}}}, nil
	}, 2)

	for range 3 {
		got, err := compare(t.Context(), "Acme/Web", "base", "head")
		if err != nil || got.Files[0].Path != "head.md" {
			t.Fatalf("compare = %+v, %v", got, err)
		}
	}
	if _, err := compare(t.Context(), "acme/web", "base", "head"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1 for the same repository, base and head", calls)
	}

	if _, err := compare(t.Context(), "acme/web", "base", "bad"); err == nil {
		t.Fatal("want the error passed through")
	}
	fail = false
	if _, err := compare(t.Context(), "acme/web", "base", "bad"); err != nil {
		t.Fatalf("errors must not be cached: %v", err)
	}
	if calls != 3 {
		t.Errorf("calls = %d, want 3 after an uncached error", calls)
	}

	if _, err := compare(t.Context(), "acme/web", "base", "third"); err != nil {
		t.Fatal(err)
	}
	if _, err := compare(t.Context(), "acme/web", "base", "head"); err != nil {
		t.Fatal(err)
	}
	if calls != 5 {
		t.Errorf("calls = %d, want 5 once the bounded cache was cleared", calls)
	}
}
