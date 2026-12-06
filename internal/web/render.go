package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/auth"
	"github.com/sharpintelligence/doorstep/internal/buildinfo"
	"github.com/sharpintelligence/doorstep/internal/core"
)

//go:embed templates/*.html
var templateFS embed.FS

var pageNames = []string{"overview", "app", "deployment", "locks", "audit", "tokens", "token_created", "confirm_migration", "error"}

var notices = map[string]string{
	"deploy_queued":    "Deploy queued.",
	"deploy_exists":    "A deploy of this commit was already queued or running; this is that deployment.",
	"deploy_cancelled": "Deployment cancelled.",
	"rollback_queued":  "Rollback queued. The version it replaces is blocked from deploying again automatically.",
	"blocked":          "Version blocked. It will not be deployed automatically until it is unblocked.",
	"block_exists":     "This version was already blocked.",
	"unblocked":        "Block removed.",
	"locked":           "App locked.",
	"unlocked":         "App unlocked.",
	"global_locked":    "All apps locked.",
	"global_unlocked":  "Global lock released.",
	"token_revoked":    "Token revoked.",
}

type crumb struct {
	Text    string
	URL     string
	Current bool
}

type page struct {
	Title     string
	Nav       string
	Crumbs    []crumb
	Status    string
	Freeze    *core.Lock
	Active    int
	frozen    bool
	locks     int
	blocks    int
	blocksSet bool
	Principal auth.Principal
	SignedIn  bool
	CSRF      string
	Notice    string
	Error     string
	Live      string
	Build     buildinfo.Info
	Content   any
}

func (p page) IsAdmin() bool {
	return p.SignedIn && p.Principal.Allows(core.RoleAdmin)
}

func (p page) CanOperate() bool {
	return p.SignedIn && p.Principal.Allows(core.RoleDeployer)
}

func (p page) Session() bool {
	return p.SignedIn && p.Principal.Method == auth.MethodSession
}

func (p page) ActorName() string {
	if p.Principal.Actor.Name != "" {
		return p.Principal.Actor.Name
	}
	return p.Principal.Actor.String()
}

func (h *Handler) parseTemplates() (map[string]*template.Template, error) {
	base, err := template.New("layout.html").Funcs(h.funcs()).ParseFS(templateFS, "templates/layout.html", "templates/chips.html", "templates/promoted.html")
	if err != nil {
		return nil, fmt.Errorf("web: parse layout: %w", err)
	}
	pages := make(map[string]*template.Template, len(pageNames))
	for _, name := range pageNames {
		clone, err := base.Clone()
		if err != nil {
			return nil, fmt.Errorf("web: clone layout for %s: %w", name, err)
		}
		if pages[name], err = clone.ParseFS(templateFS, "templates/"+name+".html"); err != nil {
			return nil, fmt.Errorf("web: parse %s: %w", name, err)
		}
	}
	return pages, nil
}

func (h *Handler) newPage(r *http.Request, title, nav string, content any) page {
	p := page{Title: title, Nav: nav, Build: h.build, Content: content}
	if principal, ok := auth.PrincipalFrom(r.Context()); ok {
		p.Principal, p.SignedIn = principal, true
		p.CSRF = auth.CSRFToken(r.Context())
	}
	if msg, ok := notices[r.URL.Query().Get("notice")]; ok && r.Method == http.MethodGet {
		p.Notice = msg
	}
	return p
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, status int, name string, p page) {
	if p.SignedIn {
		h.readShell(r.Context(), &p)
	}
	if p.Freeze != nil && p.Status != "" && p.Nav != "locks" {
		p.Status = "Deploys are frozen. " + p.Status
	}
	var buf bytes.Buffer
	if err := h.pages[name].ExecuteTemplate(&buf, "layout", p); err != nil {
		h.logger.ErrorContext(r.Context(), "rendering page failed", slog.String("page", name), slog.String("error", err.Error()))
		setSecurityHeaders(w)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	setSecurityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = buf.WriteTo(w)
	}
}

func (p *page) setLocks(global *core.Lock, count int) {
	p.Freeze, p.locks, p.frozen = global, count, true
}

func (p *page) setBlocks(count int) {
	p.blocks, p.blocksSet = count, true
}

func (h *Handler) readShell(ctx context.Context, p *page) {
	known := true
	if !p.frozen {
		locks, err := h.locks.List(ctx)
		if err != nil {
			h.logger.WarnContext(ctx, "reading the locks for the freeze strip and navigation failed", slog.String("error", err.Error()))
			known = false
		} else {
			for _, l := range locks {
				if l.Global {
					p.Freeze = &l
				}
			}
			p.locks = len(locks)
		}
	}
	if !p.blocksSet {
		blocks, err := h.blockList.CountActiveBlocks(ctx)
		if err != nil {
			h.logger.WarnContext(ctx, "counting active blocks for navigation failed", slog.String("error", err.Error()))
			known = false
		} else {
			p.blocks = blocks
		}
	}
	if known {
		p.Active = p.locks + p.blocks
	}
}

type errorView struct {
	Status  int
	Heading string
	Message string
	SignIn  string
}

func (h *Handler) renderError(w http.ResponseWriter, r *http.Request, status int, heading, message string) {
	view := errorView{Status: status, Heading: heading, Message: message}
	if status == http.StatusUnauthorized && h.signIn {
		view.SignIn = auth.LoginPath + "?return_to=" + url.QueryEscape(auth.SafeReturnPath(returnPathFor(r)))
	}
	h.render(w, r, status, "error", h.newPage(r, heading, "", view))
}

func returnPathFor(r *http.Request) string {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return r.URL.RequestURI()
	}
	return r.Header.Get("Referer")
}

func (h *Handler) internalError(w http.ResponseWriter, r *http.Request, err error) {
	h.logger.ErrorContext(r.Context(), "web request failed",
		slog.String("method", r.Method), slog.String("path", r.URL.Path), slog.String("error", err.Error()))
	h.renderError(w, r, http.StatusInternalServerError, "Something went wrong", "doorstep could not complete this request. The error was logged; try again.")
}

func (h *Handler) notFound(w http.ResponseWriter, r *http.Request) {
	h.renderError(w, r, http.StatusNotFound, "Not found", "There is no page at this address.")
}

func seeOther(w http.ResponseWriter, path, notice string) {
	target := auth.SafeReturnPath(path)
	if notice != "" {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target += sep + "notice=" + url.QueryEscape(notice)
	}
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusSeeOther)
}

func prettyJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return string(raw)
	}
	return buf.String()
}
