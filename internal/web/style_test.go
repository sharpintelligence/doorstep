package web

import (
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
)

var (
	customProperty = regexp.MustCompile(`(--[a-z0-9-]+)\s*:\s*([^;]+);`)
	varReference   = regexp.MustCompile(`^var\((--[a-z0-9-]+)\)$`)
	hexColour      = regexp.MustCompile(`^#[0-9a-f]{6}$`)
	classAttribute = regexp.MustCompile(`class="([^"{]*)"`)
)

type theme map[string]string

func stylesheet(t *testing.T) string {
	t.Helper()
	data, err := staticFS.ReadFile("static/app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	return string(data)
}

func block(t *testing.T, css, opener string) string {
	t.Helper()
	start := strings.Index(css, opener)
	if start < 0 {
		t.Fatalf("app.css has no %q block", opener)
	}
	body := css[start+len(opener):]
	end := strings.Index(body, "}")
	if end < 0 {
		t.Fatalf("app.css: %q block is not closed", opener)
	}
	return body[:end]
}

func properties(body string) theme {
	out := theme{}
	for _, m := range customProperty.FindAllStringSubmatch(body, -1) {
		out[m[1]] = strings.TrimSpace(m[2])
	}
	return out
}

func themes(t *testing.T) map[string]theme {
	t.Helper()
	css := stylesheet(t)
	light := properties(block(t, css, ":root {"))
	media := "@media (prefers-color-scheme: dark) {"
	at := strings.Index(css, media)
	if at < 0 {
		t.Fatal("app.css has no dark colour scheme")
	}
	overrides := properties(block(t, css[at+len(media):], ":root {"))
	dark := maps.Clone(light)
	for name, value := range overrides {
		if _, ok := light[name]; !ok {
			t.Errorf("dark token %s has no light value", name)
		}
		dark[name] = value
	}
	for name, value := range light {
		if _, ok := overrides[name]; !ok && hexColour.MatchString(value) {
			t.Errorf("colour token %s has no dark value; give it one or alias another token with var()", name)
		}
	}
	return map[string]theme{"light": light, "dark": dark}
}

func (th theme) colour(name string) (string, error) {
	for range 8 {
		value, ok := th[name]
		if !ok {
			return "", fmt.Errorf("token %s is not defined", name)
		}
		if m := varReference.FindStringSubmatch(value); m != nil {
			name = m[1]
			continue
		}
		if !hexColour.MatchString(value) {
			return "", fmt.Errorf("token %s = %q, want a lowercase #rrggbb colour or var()", name, value)
		}
		return value, nil
	}
	return "", fmt.Errorf("token %s: var() chain too long", name)
}

func luminance(hex string) float64 {
	channel := func(i int) float64 {
		v, _ := strconv.ParseUint(hex[i:i+2], 16, 8)
		c := float64(v) / 255
		if c <= 0.04045 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	return 0.2126*channel(1) + 0.7152*channel(3) + 0.0722*channel(5)
}

func contrast(a, b string) float64 {
	la, lb := luminance(a), luminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

func TestContrastRatio(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		a, b string
		want float64
	}{
		{"#000000", "#ffffff", 21},
		{"#ffffff", "#ffffff", 1},
		{"#777777", "#ffffff", 4.48},
		{"#2b56c6", "#ffffff", 6.46},
	} {
		if got := contrast(tc.a, tc.b); math.Abs(got-tc.want) > 0.01 {
			t.Errorf("contrast(%s, %s) = %.2f, want %.2f", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestStatusRolesAndTextMeetContrast(t *testing.T) {
	t.Parallel()

	type pair struct {
		fg, bg string
		min    float64
	}
	all := themes(t)
	light := all["light"]
	isColour := func(name string) bool {
		_, err := light.colour(name)
		return err == nil
	}
	names := slices.Sorted(maps.Keys(light))
	var surfaces, roles []string
	for _, name := range names {
		if name == "--bg" || strings.HasPrefix(name, "--surface") {
			surfaces = append(surfaces, name)
		}
		if role, ok := strings.CutSuffix(name, "-fg"); ok {
			roles = append(roles, role)
		}
	}
	if len(surfaces) < 3 || len(roles) < 7 {
		t.Fatalf("found surfaces %v and roles %v in app.css", surfaces, roles)
	}
	var pairs []pair
	for _, role := range roles {
		pairs = append(pairs,
			pair{role + "-fg", role + "-bg", 6},
			pair{role + "-border", role + "-bg", 3},
		)
	}
	for _, name := range names {
		if !isColour(name) {
			continue
		}
		minimum := 0.0
		switch {
		case name == "--text":
			minimum = 7
		case strings.HasPrefix(name, "--text-"), strings.HasPrefix(name, "--accent"), name == "--fail-fg":
			minimum = 4.5
		case name == "--focus", name == "--border-strong":
			minimum = 3
		}
		if minimum > 0 {
			for _, bg := range surfaces {
				pairs = append(pairs, pair{name, bg, minimum})
			}
		}
		if fill, ok := strings.CutPrefix(name, "--on-"); ok {
			for _, state := range []string{"", "-hover", "-pressed"} {
				pairs = append(pairs, pair{name, "--" + fill + state, 4.5})
			}
		}
	}

	for name, th := range all {
		for _, p := range pairs {
			fg, err := th.colour(p.fg)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			bg, err := th.colour(p.bg)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			if got := contrast(fg, bg); got < p.min {
				t.Errorf("%s: %s %s on %s %s = %.2f:1, want at least %.1f:1", name, p.fg, fg, p.bg, bg, got, p.min)
			}
		}
	}
}

func TestStylesheetStylesEveryTemplateClass(t *testing.T) {
	t.Parallel()

	css := stylesheet(t)
	names := map[string]bool{}
	entries, err := templateFS.ReadDir("templates")
	if err != nil {
		t.Fatalf("read templates: %v", err)
	}
	for _, e := range entries {
		data, err := templateFS.ReadFile("templates/" + e.Name())
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		for _, m := range classAttribute.FindAllStringSubmatch(string(data), -1) {
			for _, c := range strings.Fields(m[1]) {
				names[c] = true
			}
		}
	}
	var dynamic []string
	for _, s := range []core.State{core.StateQueued, core.StateSyncing, core.StateSucceeded, core.StateFailed, core.StateCancelled, core.StateSkipped} {
		dynamic = append(dynamic, stateClass(s))
	}
	for _, s := range []core.GateStatus{core.GatePending, core.GatePassed, core.GateFailed, core.GateSkipped} {
		dynamic = append(dynamic, gateClass(s))
	}
	for _, v := range []string{"version", "configuration", "transient", "other"} {
		dynamic = append(dynamic, verdictClass(v))
	}
	for _, classes := range dynamic {
		for _, c := range strings.Fields(classes) {
			names[c] = true
		}
	}
	if len(names) < 10 {
		t.Fatalf("found only %d classes in the templates", len(names))
	}
	for _, c := range slices.Sorted(maps.Keys(names)) {
		if !regexp.MustCompile(`\.` + regexp.QuoteMeta(c) + `\b[^-]`).MatchString(css) {
			t.Errorf("class %q is used by the templates but app.css has no rule for it", c)
		}
	}
}
