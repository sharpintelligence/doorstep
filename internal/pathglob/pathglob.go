package pathglob

import (
	"errors"
	"fmt"
	"path"
	"strings"
)

const anySegments = "**"

var ErrBadPattern = errors.New("bad path pattern")

func Validate(pattern string) error {
	if pattern == "" {
		return fmt.Errorf("%w: empty", ErrBadPattern)
	}
	if strings.HasPrefix(pattern, "/") || strings.HasSuffix(pattern, "/") {
		return fmt.Errorf("%w: %q must be relative to the repository root, without a leading or trailing slash", ErrBadPattern, pattern)
	}
	previous := ""
	for seg := range strings.SplitSeq(pattern, "/") {
		if seg == anySegments && previous == anySegments {
			return fmt.Errorf("%w: %q repeats ** in consecutive segments", ErrBadPattern, pattern)
		}
		previous = seg
		switch {
		case seg == "":
			return fmt.Errorf("%w: %q has an empty segment", ErrBadPattern, pattern)
		case seg == "." || seg == "..":
			return fmt.Errorf("%w: %q must not contain %q", ErrBadPattern, pattern, seg)
		case seg == anySegments:
			continue
		case strings.Contains(seg, anySegments):
			return fmt.Errorf("%w: %q uses ** inside a segment; ** must be a whole segment", ErrBadPattern, pattern)
		}
		if _, err := path.Match(seg, ""); err != nil {
			return fmt.Errorf("%w: %q: %w", ErrBadPattern, pattern, err)
		}
	}
	return nil
}

func Match(pattern, name string) bool {
	patternSegments := strings.Split(pattern, "/")
	nameSegments := strings.Split(name, "/")
	if !namesDirectory(patternSegments) {
		return matchSegments(patternSegments, nameSegments)
	}
	for n := 1; n <= len(nameSegments); n++ {
		if matchSegments(patternSegments, nameSegments[:n]) {
			return true
		}
	}
	return false
}

func namesDirectory(pattern []string) bool {
	last := pattern[len(pattern)-1]
	return last != anySegments && !strings.ContainsAny(last, `*?[\`)
}

func MatchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if Match(p, name) {
			return true
		}
	}
	return false
}

func matchSegments(pattern, name []string) bool {
	for len(pattern) > 0 {
		if pattern[0] == anySegments {
			rest := pattern[1:]
			for i := 0; i <= len(name); i++ {
				if matchSegments(rest, name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		ok, err := path.Match(pattern[0], name[0])
		if err != nil || !ok {
			return false
		}
		pattern, name = pattern[1:], name[1:]
	}
	return len(name) == 0
}
