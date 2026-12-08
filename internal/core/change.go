package core

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const MaxChangeTextLength = 200

type Change struct {
	Subject    string
	PullNumber int
	PullTitle  string
}

func NewChange(message string, pullNumber int, pullTitle string) Change {
	return Change{Subject: firstLine(message), PullNumber: pullNumber, PullTitle: pullTitle}.Cleaned()
}

func (c Change) Cleaned() Change {
	cleaned := Change{Subject: CleanChangeText(c.Subject)}
	if c.PullNumber > 0 {
		cleaned.PullNumber = c.PullNumber
		cleaned.PullTitle = CleanChangeText(c.PullTitle)
	}
	return cleaned
}

func firstLine(message string) string {
	line, _, _ := strings.Cut(strings.TrimLeftFunc(message, unicode.IsSpace), "\n")
	return line
}

func CleanChangeText(text string) string {
	visible := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(text, ""))
	cleaned := strings.Join(strings.FieldsFunc(visible, isSpaceOrControl), " ")
	if utf8.RuneCountInString(cleaned) <= MaxChangeTextLength {
		return cleaned
	}
	runes := []rune(cleaned)
	return strings.TrimRightFunc(string(runes[:MaxChangeTextLength-1]), unicode.IsSpace) + "…"
}

func (c Change) Known() bool {
	return c.PullNumber > 0 || c.Subject != ""
}

func (c Change) Text() string {
	if c.PullTitle != "" {
		return c.PullTitle
	}
	return c.Subject
}

func (c Change) Summary() string {
	switch {
	case c.PullNumber > 0 && c.Text() != "":
		return c.Pull() + " · " + c.Text()
	case c.PullNumber > 0:
		return c.Pull()
	}
	return c.Subject
}

func (c Change) Short(limit int) string {
	summary := []rune(c.Summary())
	if len(summary) <= limit {
		return string(summary)
	}
	return strings.TrimRightFunc(string(summary[:max(limit-1, 0)]), unicode.IsSpace) + "…"
}

func (c Change) Pull() string {
	if c.PullNumber <= 0 {
		return ""
	}
	return "PR #" + strconv.Itoa(c.PullNumber)
}

func (c Change) Validate() error {
	var errs []error
	if c.PullNumber < 0 {
		errs = append(errs, fmt.Errorf("pull request number %d must not be negative", c.PullNumber))
	}
	if c.PullNumber == 0 && c.PullTitle != "" {
		errs = append(errs, errors.New("a pull request title needs a pull request number"))
	}
	for _, field := range []struct{ name, text string }{{"commit subject", c.Subject}, {"pull request title", c.PullTitle}} {
		if CleanChangeText(field.text) != field.text {
			errs = append(errs, fmt.Errorf("%s must be one cleaned line of at most %d characters", field.name, MaxChangeTextLength))
		}
	}
	return errors.Join(errs...)
}
