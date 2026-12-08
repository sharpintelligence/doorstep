package core

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNewChange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		message string
		number  int
		title   string
		want    Change
		summary string
	}{
		{name: "pull request", message: "Fix login (#12)\n\nLonger body", number: 12, title: "Fix  login\tfor\nSSO", want: Change{Subject: "Fix login (#12)", PullNumber: 12, PullTitle: "Fix login for SSO"}, summary: "PR #12 · Fix login for SSO"},
		{name: "subject only", message: "\n  Bump deps\r\nbody", want: Change{Subject: "Bump deps"}, summary: "Bump deps"},
		{name: "title ignored without a number", message: "Bump deps", title: "stray", want: Change{Subject: "Bump deps"}, summary: "Bump deps"},
		{name: "untitled pull request", message: "x", number: 7, want: Change{Subject: "x", PullNumber: 7}, summary: "PR #7 · x"},
		{name: "nothing", want: Change{}, summary: ""},
		{name: "control characters", message: "a\x00b\x1b[31mred", want: Change{Subject: "a b [31mred"}, summary: "a b [31mred"},
		{name: "bidi override", message: "Fix \u202egnp.exe", want: Change{Subject: "Fix gnp.exe"}, summary: "Fix gnp.exe"},
		{name: "emoji joiner and non-joiner", message: "Add \U0001F469\u200D\U0001F4BB badge, \u0645\u06CC\u200C\u062E\u0648\u0627\u0647\u0645", want: Change{Subject: "Add \U0001F469\U0001F4BB badge, \u0645\u06CC\u062E\u0648\u0627\u0647\u0645"}, summary: "Add \U0001F469\U0001F4BB badge, \u0645\u06CC\u062E\u0648\u0627\u0647\u0645"},
		{name: "bidi isolate and zero width space", number: 3, title: "\u2067abc\u2069 x\u200by", want: Change{PullNumber: 3, PullTitle: "abc xy"}, summary: "PR #3 · abc xy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := NewChange(tt.message, tt.number, tt.title)
			if got != tt.want {
				t.Fatalf("NewChange() = %+v, want %+v", got, tt.want)
			}
			if got.Summary() != tt.summary {
				t.Errorf("Summary() = %q, want %q", got.Summary(), tt.summary)
			}
			if got.Known() != (tt.summary != "") {
				t.Errorf("Known() = %v", got.Known())
			}
			if err := got.Validate(); err != nil {
				t.Errorf("Validate() = %v", err)
			}
		})
	}
}

func TestCleanChangeTextTruncates(t *testing.T) {
	t.Parallel()

	got := CleanChangeText(strings.Repeat("é", MaxChangeTextLength+5))
	if n := utf8.RuneCountInString(got); n != MaxChangeTextLength || !strings.HasSuffix(got, "…") {
		t.Fatalf("CleanChangeText() has %d runes, ends %q", n, got[len(got)-6:])
	}
	if CleanChangeText(got) != got {
		t.Error("cleaning a truncated text changed it again")
	}
}

func TestChangeCleaned(t *testing.T) {
	t.Parallel()

	stored := Change{Subject: "Fix \u202elogin\nbody", PullNumber: -2, PullTitle: "orphan"}
	got := stored.Cleaned()
	if got != (Change{Subject: "Fix login body"}) {
		t.Fatalf("Cleaned() = %+v", got)
	}
	if err := got.Validate(); err != nil {
		t.Errorf("Validate(Cleaned()) = %v", err)
	}
}

func TestChangeValidate(t *testing.T) {
	t.Parallel()

	for _, c := range []Change{
		{PullNumber: -1},
		{PullTitle: "orphan"},
		{Subject: "two\nlines"},
		{PullNumber: 1, PullTitle: strings.Repeat("a", MaxChangeTextLength+1)},
	} {
		if c.Validate() == nil {
			t.Errorf("Validate(%+v) = nil", c)
		}
	}
}
