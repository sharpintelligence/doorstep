package web

import (
	"encoding/json"
	"html/template"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/auth"
	"github.com/sharpintelligence/doorstep/internal/core"
)

const (
	shortSHALength    = 7
	shortDigestLength = len("sha256:") + 12
	shortChangeLength = 60
)

var evidenceLinkKeys = []string{"logs_url", "url"}

type link struct {
	URL  string
	Text string
}

type changeView struct {
	Pull  link
	Title string
}

func (h *Handler) funcs() template.FuncMap {
	return template.FuncMap{
		"asset":         h.static.url,
		"shortSHA":      shortSHA,
		"shortDigest":   shortDigest,
		"relTime":       h.relTime,
		"isoTime":       isoTime,
		"absTime":       absTime,
		"stateChip":     stateChip,
		"gateChip":      gateChip,
		"verdictChip":   verdictChip,
		"flagChip":      flagChip,
		"roleChip":      roleChip,
		"priorityChip":  priorityChip,
		"isRetry":       isRetryEvent,
		"commitLink":    h.commitLink,
		"change":        h.change,
		"shortChange":   shortChange,
		"revisionLink":  h.revisionLink,
		"prettyJSON":    prettyJSON,
		"evidenceLinks": evidenceLinks,
		"csrfHeaders":   csrfHeaders,
		"pathEscape":    url.PathEscape,
		"deployment":    core.DeploymentPath,
		"describedBy":   describedBy,
		"blockRowView":  newBlockRowView,
		"blockItemView": newBlockItemView,
	}
}

// blockRowView carries the page into a shared block table row, which needs it
// for the operator controls and the CSRF token.
type blockRowView struct {
	Page page
	Row  blockRow
}

func newBlockRowView(p page, row blockRow) blockRowView {
	return blockRowView{Page: p, Row: row}
}

// blockItemView does the same for a block on an app's page.
type blockItemView struct {
	Page  page
	Block core.Block
}

func newBlockItemView(p page, b core.Block) blockItemView {
	return blockItemView{Page: p, Block: b}
}

func describedBy(ids ...any) string {
	var out []string
	for _, id := range ids {
		if s, ok := id.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, " ")
}

func shortSHA(sha string) string {
	return sha[:min(len(sha), shortSHALength)]
}

func shortDigest(d core.Digest) string {
	return string(d)[:min(len(d), shortDigestLength)]
}

func asTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t, !t.IsZero()
	case *time.Time:
		if t == nil {
			return time.Time{}, false
		}
		return *t, !t.IsZero()
	default:
		return time.Time{}, false
	}
}

func isoTime(v any) string {
	t, ok := asTime(v)
	if !ok {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func absTime(v any) string {
	t, ok := asTime(v)
	if !ok {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

func (h *Handler) relTime(v any) string {
	t, ok := asTime(v)
	if !ok {
		return ""
	}
	d := h.now().Sub(t)
	future := d < 0
	if future {
		d = -d
	}
	var amount string
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		amount = plural(int(d/time.Minute), "minute")
	case d < 48*time.Hour:
		amount = plural(int(d/time.Hour), "hour")
	default:
		amount = plural(int(d/(24*time.Hour)), "day")
	}
	if future {
		return "in " + amount
	}
	return amount + " ago"
}

func plural(n int, unit string) string {
	s := strconv.Itoa(n) + " " + unit
	if n != 1 {
		s += "s"
	}
	return s
}

func (h *Handler) commitLink(repository, sha string) link {
	l := link{Text: shortSHA(sha)}
	if h.commitURL != nil && strings.Count(repository, "/") == 1 && core.ValidateCommitSHA(sha) == nil {
		l.URL = h.commitURL(repository, sha)
	}
	return l
}

func (h *Handler) change(repository string, c core.Change) *changeView {
	if !c.Known() {
		return nil
	}
	v := changeView{Pull: link{Text: c.Pull()}, Title: c.Text()}
	if c.PullNumber > 0 && h.pullURL != nil && strings.Count(repository, "/") == 1 {
		v.Pull.URL = h.pullURL(repository, c.PullNumber)
	}
	return &v
}

func shortChange(c core.Change) string {
	return c.Short(shortChangeLength)
}

func (h *Handler) revisionLink(repository, revision string) link {
	if core.ValidateCommitSHA(revision) == nil {
		return h.commitLink(repository, revision)
	}
	return link{Text: revision}
}

func evidenceLinks(raw json.RawMessage) []link {
	var fields map[string]any
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	var links []link
	for _, key := range evidenceLinkKeys {
		value, ok := fields[key].(string)
		if !ok {
			continue
		}
		u, err := url.Parse(value)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			continue
		}
		links = append(links, link{URL: u.String(), Text: key})
	}
	return links
}

func csrfHeaders(token string) (string, error) {
	data, err := json.Marshal(map[string]string{auth.CSRFHeader: token})
	return string(data), err
}
