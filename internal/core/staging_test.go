package core

import (
	"errors"
	"strings"
	"testing"
)

func TestNewStagingRun(t *testing.T) {
	t.Parallel()

	run, err := NewStagingRun("blog", 42)
	if err != nil {
		t.Fatalf("NewStagingRun() error = %v", err)
	}
	if !strings.HasPrefix(run.Environment(), "blog-stage-42-") || len(run.Nonce) != StagingNonceLength {
		t.Fatalf("Environment() = %s", run.Environment())
	}
	other, err := NewStagingRun("blog", 42)
	if err != nil || other.Nonce == run.Nonce {
		t.Fatalf("second run = %+v, %v; want a fresh nonce", other, err)
	}
	parsed, err := ParseStagingEnvironment("blog", run.Environment())
	if err != nil || parsed != run {
		t.Fatalf("ParseStagingEnvironment(%s) = %+v, %v", run.Environment(), parsed, err)
	}
}

func TestStagingRunNameFitsAKubernetesName(t *testing.T) {
	t.Parallel()

	app := strings.Repeat("a", MaxStagingAppNameLen)
	run := StagingRun{App: app, Deployment: 999_999_999_999, Nonce: "abcdef"}
	if err := run.Validate(); err != nil {
		t.Fatalf("Validate() of the longest allowed name = %v", err)
	}
	if got := len(run.Environment()); got != 63 {
		t.Fatalf("len(Environment()) = %d, want 63", got)
	}
	run.App += "a"
	if err := run.Validate(); !errors.Is(err, ErrInvalidStagingRun) {
		t.Fatalf("Validate() of a 64-character name = %v", err)
	}
}

func TestStagingRunRejectsAppsThatAreNotDNSLabels(t *testing.T) {
	t.Parallel()

	for _, app := range []string{"", "a/b", "Blog", "-blog", "blog-", "blog_x"} {
		if err := (StagingRun{App: app, Deployment: 1, Nonce: "abcdef"}).Validate(); !errors.Is(err, ErrInvalidStagingRun) {
			t.Errorf("Validate() of app %q = %v", app, err)
		}
	}
}

func TestParseStagingEnvironmentRejects(t *testing.T) {
	t.Parallel()

	for _, name := range []string{
		"blog-stage-42",
		"blog-stage-42-ABCDEF",
		"blog-stage-42-abcde",
		"blog-stage-42-abcdefa",
		"blog-stage--abcdef",
		"blog-stage-042-abcdef",
		"blog-stage-x2-abcdef",
		"blog-stage-0-abcdef",
		"blog-stage-99999999999999999999-abcdef",
		"api-stage-42-abcdef",
		"blog-42-abcdef",
	} {
		if run, err := ParseStagingEnvironment("blog", name); !errors.Is(err, ErrInvalidStagingRun) {
			t.Errorf("ParseStagingEnvironment(%q) = %+v, %v; want ErrInvalidStagingRun", name, run, err)
		}
	}
}
