package web

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sharpintelligence/doorstep/internal/auth"
	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/deploys"
	"github.com/sharpintelligence/doorstep/internal/locks"
	"github.com/sharpintelligence/doorstep/internal/rollback"
)

type confirmMigrationView struct {
	App        App
	To         core.Deployment
	Migrations []core.Deployment
	ToNumber   string
	Reason     string
}

func (h *Handler) formPrincipal(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, auth.MaxFormBytes)
	if err := r.ParseForm(); err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			h.renderError(w, r, http.StatusRequestEntityTooLarge, "Form too large", "The form was larger than doorstep accepts.")
			return auth.Principal{}, false
		}
		h.renderError(w, r, http.StatusBadRequest, "Bad form", "The form could not be read.")
		return auth.Principal{}, false
	}
	p, ok := auth.PrincipalFrom(r.Context())
	if !ok {
		h.renderError(w, r, http.StatusUnauthorized, "Sign-in required", "Sign in to continue.")
	}
	return p, ok
}

func appPath(app App) string {
	return "/apps/" + url.PathEscape(app.Name)
}

func returnPath(r *http.Request, fallback string) string {
	if r.PostFormValue("return") == locksPath {
		return locksPath
	}
	return fallback
}

func (h *Handler) renderFailure(w http.ResponseWriter, r *http.Request, app App, status int, message string) {
	if returnPath(r, "") == locksPath {
		h.renderLocks(w, r, status, message, locksForm{})
		return
	}
	h.renderApp(w, r, app, 0, status, message, appForm{})
}

func (h *Handler) deploy(w http.ResponseWriter, r *http.Request) {
	app, ok := h.lookupApp(w, r)
	if !ok {
		return
	}
	principal, ok := h.formPrincipal(w, r)
	if !ok {
		return
	}
	form := appForm{
		CommitSHA:    strings.TrimSpace(r.PostFormValue("commit_sha")),
		Urgent:       r.PostFormValue("urgent") != "",
		DeployReason: r.PostFormValue("reason"),
		Failed:       "deploy",
	}
	result, err := h.deploys.Deploy(r.Context(), deploys.Request{
		Target:    app.Target,
		CommitSHA: form.CommitSHA,
		Urgent:    form.Urgent,
		Reason:    form.DeployReason,
		Actor:     principal.Actor,
		Role:      principal.Role,
	})
	if err == nil {
		notice := "deploy_queued"
		if !result.Created {
			notice = "deploy_exists"
		}
		seeOther(w, result.Deployment.Path(), notice)
		return
	}
	status, message := deployError(err, app)
	if status == http.StatusInternalServerError {
		h.internalError(w, r, err)
		return
	}
	h.renderApp(w, r, app, 0, status, message, form)
}

func deployError(err error, app App) (int, string) {
	if blocked, ok := errors.AsType[*core.BlockedError](err); ok {
		return http.StatusConflict, "Not deployed: " + blocked.Error() + ". Remove the block first if the version is safe again."
	}
	switch {
	case errors.Is(err, deploys.ErrInvalidRequest):
		return http.StatusBadRequest, "Not deployed: the commit must be a full 40 character SHA and the reason at most 500 characters."
	case errors.Is(err, deploys.ErrUnknownApp):
		return http.StatusNotFound, "Not deployed: " + app.Name + " is not configured."
	case errors.Is(err, deploys.ErrCommitNotFound):
		return http.StatusNotFound, "Not deployed: the commit does not exist in " + app.Repository + "."
	case errors.Is(err, deploys.ErrCommitNotOnBranch):
		return http.StatusConflict, "Not deployed: the commit is not on " + app.Branch + " of " + app.Repository + ". Only merged commits can be deployed."
	case errors.Is(err, deploys.ErrUnavailable):
		return http.StatusServiceUnavailable, "Not deployed: GitHub or migration detection is unavailable. Try again in a moment."
	case errors.Is(err, deploys.ErrNotCancellable):
		return http.StatusConflict, "The deployment has already finished, so there is nothing to cancel."
	case errors.Is(err, core.ErrStateConflict):
		return http.StatusServiceUnavailable, "The deployment changed while it was being cancelled. Try again."
	default:
		return http.StatusInternalServerError, ""
	}
}

func (h *Handler) cancel(w http.ResponseWriter, r *http.Request) {
	d, ok := h.lookupDeployment(w, r)
	if !ok {
		return
	}
	h.cancelDeployment(w, r, d.ID)
}

func (h *Handler) cancelByID(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		h.renderError(w, r, http.StatusNotFound, "Unknown deployment", "Deployment ids are positive whole numbers.")
		return
	}
	h.cancelDeployment(w, r, id)
}

func (h *Handler) cancelDeployment(w http.ResponseWriter, r *http.Request, id core.DeploymentID) {
	principal, ok := h.formPrincipal(w, r)
	if !ok {
		return
	}
	reason := r.PostFormValue("reason")
	cancelled, err := h.deploys.Cancel(r.Context(), deploys.CancelRequest{ID: id, Reason: reason, Actor: principal.Actor, Role: principal.Role})
	switch {
	case err == nil:
		seeOther(w, cancelled.Path(), "deploy_cancelled")
		return
	case errors.Is(err, core.ErrNotFound):
		h.renderError(w, r, http.StatusNotFound, "Unknown deployment", "The deployment does not exist.")
		return
	case errors.Is(err, deploys.ErrInvalidRequest):
		h.renderDeployment(w, r, id, http.StatusBadRequest, "Not cancelled: the reason must be at most 500 characters.", reason)
		return
	}
	status, message := deployError(err, App{})
	if status == http.StatusInternalServerError {
		h.internalError(w, r, err)
		return
	}
	h.renderDeployment(w, r, id, status, message, reason)
}

func (h *Handler) rollback(w http.ResponseWriter, r *http.Request) {
	app, ok := h.lookupApp(w, r)
	if !ok {
		return
	}
	principal, ok := h.formPrincipal(w, r)
	if !ok {
		return
	}
	toRaw := strings.TrimSpace(r.PostFormValue("to_deployment_number"))
	idRaw := ""
	if toRaw == "" {
		idRaw = strings.TrimSpace(r.PostFormValue("to_deployment_id"))
	}
	form := appForm{RollbackTo: toRaw, RollbackToID: idRaw, RollbackReason: r.PostFormValue("reason"), Failed: "rollback"}
	req := rollback.Request{
		Target:           app.Target,
		Reason:           form.RollbackReason,
		ConfirmMigration: r.PostFormValue("confirm_migration_rollback") == "1",
		Actor:            principal.Actor,
		Role:             principal.Role,
	}
	if toRaw != "" {
		to, err := parseNumber(toRaw)
		if err != nil {
			h.renderApp(w, r, app, 0, http.StatusBadRequest, "Not rolled back: the deployment to roll back to must be a deployment number.", form)
			return
		}
		req.ToNumber = &to
	}
	if idRaw != "" {
		to, err := parseID(idRaw)
		if err != nil {
			h.renderApp(w, r, app, 0, http.StatusBadRequest, "Not rolled back: the deployment to roll back to must be a deployment number.", appForm{RollbackReason: form.RollbackReason, Failed: "rollback"})
			return
		}
		req.ToDeployment = &to
	}
	result, err := h.rollbacks.Rollback(r.Context(), req)
	if err == nil {
		seeOther(w, result.Rollback.Path(), "rollback_queued")
		return
	}
	if crossing, ok := errors.AsType[*core.MigrationRollbackError](err); ok {
		view := confirmMigrationView{App: app, To: crossing.To, Migrations: crossing.Migrations, ToNumber: toRaw, Reason: form.RollbackReason}
		if idRaw != "" {
			view.ToNumber = strconv.FormatInt(int64(crossing.To.Number), 10)
		}
		p := h.newPage(r, "Confirm rollback of "+app.Name, "apps", view)
		p.Crumbs = []crumb{{Text: "Apps", URL: "/"}, {Text: app.Name, URL: "/apps/" + url.PathEscape(app.Name)}}
		h.render(w, r, http.StatusConflict, "confirm_migration", p)
		return
	}
	status, message := rollbackError(err)
	if status == http.StatusInternalServerError {
		h.internalError(w, r, err)
		return
	}
	h.renderApp(w, r, app, 0, status, message, form)
}

func rollbackError(err error) (int, string) {
	if inProgress, ok := errors.AsType[*core.RollbackInProgressError](err); ok {
		return http.StatusConflict, "Not rolled back: " + inProgress.Error() + "."
	}
	if blocked, ok := errors.AsType[*core.BlockedError](err); ok {
		return http.StatusConflict, "Not rolled back: the version to roll back to is blocked: " + blocked.Error() + "."
	}
	switch {
	case errors.Is(err, core.ErrNoRollbackTarget):
		return http.StatusConflict, "Not rolled back: there is no earlier successful, unblocked version to roll back to."
	case errors.Is(err, core.ErrInvalidRollback):
		return http.StatusBadRequest, "Not rolled back: " + err.Error()
	case errors.Is(err, core.ErrStateConflict):
		return http.StatusServiceUnavailable, "Not rolled back: deployments changed while the rollback was requested. Try again."
	default:
		return http.StatusInternalServerError, ""
	}
}

func parseBlockRef(raw string) (core.BlockRef, bool) {
	ref, err := core.ParseBlockRef(raw)
	return ref, err == nil
}

type blockOutcome struct {
	status  int
	message string
	notice  string
}

func (h *Handler) takeBlock(r *http.Request, principal auth.Principal, app App, form appForm) (blockOutcome, error) {
	ref, valid := parseBlockRef(strings.ToLower(strings.TrimSpace(form.BlockRef)))
	if !valid {
		return blockOutcome{status: http.StatusBadRequest, message: "Not blocked: name a sha256 digest or a full commit SHA."}, nil
	}
	_, created, err := h.blocks.Block(r.Context(), rollback.BlockRequest{
		Target: app.Target,
		Ref:    ref,
		Reason: form.BlockReason,
		Actor:  principal.Actor,
		Role:   principal.Role,
	})
	switch {
	case errors.Is(err, core.ErrInvalidBlock):
		return blockOutcome{status: http.StatusBadRequest, message: "Not blocked: " + err.Error()}, nil
	case err != nil:
		return blockOutcome{}, err
	case created:
		return blockOutcome{notice: "blocked"}, nil
	default:
		return blockOutcome{notice: "block_exists"}, nil
	}
}

func (h *Handler) block(w http.ResponseWriter, r *http.Request) {
	app, ok := h.lookupApp(w, r)
	if !ok {
		return
	}
	principal, ok := h.formPrincipal(w, r)
	if !ok {
		return
	}
	values := appForm{BlockRef: r.PostFormValue("ref"), BlockReason: r.PostFormValue("reason"), Failed: "block"}
	out, err := h.takeBlock(r, principal, app, values)
	switch {
	case err != nil:
		h.internalError(w, r, err)
	case out.status != 0:
		h.renderApp(w, r, app, 0, out.status, out.message, values)
	default:
		seeOther(w, appPath(app), out.notice)
	}
}

func (h *Handler) blockFromLocks(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.formPrincipal(w, r)
	if !ok {
		return
	}
	form := locksForm{
		Failed:      "block",
		BlockApp:    r.PostFormValue("app"),
		BlockRef:    r.PostFormValue("ref"),
		BlockReason: r.PostFormValue("reason"),
	}
	app, known := h.byName[form.BlockApp]
	if !known {
		h.renderLocks(w, r, http.StatusBadRequest, "Not blocked: choose one of the configured apps.", form)
		return
	}
	out, err := h.takeBlock(r, principal, app, appForm{BlockRef: form.BlockRef, BlockReason: form.BlockReason})
	switch {
	case err != nil:
		h.internalError(w, r, err)
	case out.status != 0:
		h.renderLocks(w, r, out.status, out.message, form)
	default:
		seeOther(w, locksPath, out.notice)
	}
}

func (h *Handler) unblock(w http.ResponseWriter, r *http.Request) {
	app, ok := h.lookupApp(w, r)
	if !ok {
		return
	}
	principal, ok := h.formPrincipal(w, r)
	if !ok {
		return
	}
	ref, err := core.ParseBlockRef(strings.TrimSpace(r.PostFormValue("ref")))
	if err != nil {
		h.renderFailure(w, r, app, http.StatusBadRequest, "Not unblocked: name a sha256 digest or a full commit SHA.")
		return
	}
	_, err = h.blocks.Unblock(r.Context(), app.Target, ref, principal.Actor, principal.Role)
	switch {
	case err == nil:
		seeOther(w, returnPath(r, appPath(app)), "unblocked")
	case errors.Is(err, core.ErrNotFound):
		h.renderFailure(w, r, app, http.StatusNotFound, "Not unblocked: "+ref.String()+" is not blocked for "+app.Name+".")
	case errors.Is(err, core.ErrInvalidBlock):
		h.renderFailure(w, r, app, http.StatusBadRequest, "Not unblocked: "+err.Error())
	default:
		h.internalError(w, r, err)
	}
}

func lockRequest(r *http.Request, principal auth.Principal, target *core.Target) (locks.Request, lockForm, string) {
	form := lockForm{Reason: r.PostFormValue("reason"), ExpiresIn: strings.TrimSpace(r.PostFormValue("expires_in"))}
	req := locks.Request{Target: target, Reason: form.Reason, Actor: principal.Actor, Role: principal.Role}
	if form.ExpiresIn != "" {
		d, err := time.ParseDuration(form.ExpiresIn)
		if err != nil {
			return locks.Request{}, form, `Not locked: the expiry must be a duration with a unit, such as "2h" or "30m".`
		}
		req.ExpiresIn = &d
	}
	return req, form, ""
}

func lockError(err error) (int, string) {
	if held, ok := errors.AsType[*core.LockHeldError](err); ok {
		return http.StatusConflict, "Not locked: " + held.Error()
	}
	switch {
	case errors.Is(err, core.ErrInvalidLock):
		return http.StatusBadRequest, "Not locked: " + err.Error()
	case errors.Is(err, core.ErrLockContended):
		return http.StatusServiceUnavailable, "Not locked: the lock changed while it was being taken. Try again."
	default:
		return http.StatusInternalServerError, ""
	}
}

func (h *Handler) takeLock(r *http.Request, principal auth.Principal, app App) (lockForm, int, string, error) {
	target := app.Target
	req, form, message := lockRequest(r, principal, &target)
	if message != "" {
		return form, http.StatusBadRequest, message, nil
	}
	if _, err := h.locks.Lock(r.Context(), req); err != nil {
		status, message := lockError(err)
		if status == http.StatusInternalServerError {
			return form, 0, "", err
		}
		return form, status, message, nil
	}
	return form, 0, "", nil
}

func (h *Handler) lockApp(w http.ResponseWriter, r *http.Request) {
	app, ok := h.lookupApp(w, r)
	if !ok {
		return
	}
	principal, ok := h.formPrincipal(w, r)
	if !ok {
		return
	}
	form, status, message, err := h.takeLock(r, principal, app)
	switch {
	case err != nil:
		h.internalError(w, r, err)
	case status != 0:
		h.renderApp(w, r, app, 0, status, message, appForm{LockReason: form.Reason, LockExpiresIn: form.ExpiresIn, Failed: "lock"})
	default:
		seeOther(w, appPath(app), "locked")
	}
}

func (h *Handler) lockFromLocks(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.formPrincipal(w, r)
	if !ok {
		return
	}
	name := r.PostFormValue("app")
	app, known := h.byName[name]
	if !known {
		form := locksForm{Failed: "lock", LockApp: name, AppLock: lockForm{Reason: r.PostFormValue("reason"), ExpiresIn: strings.TrimSpace(r.PostFormValue("expires_in"))}}
		h.renderLocks(w, r, http.StatusBadRequest, "Not locked: choose one of the configured apps.", form)
		return
	}
	form, status, message, err := h.takeLock(r, principal, app)
	switch {
	case err != nil:
		h.internalError(w, r, err)
	case status != 0:
		h.renderLocks(w, r, status, message, locksForm{Failed: "lock", LockApp: name, AppLock: form})
	default:
		seeOther(w, locksPath, "locked")
	}
}

func (h *Handler) unlockApp(w http.ResponseWriter, r *http.Request) {
	app, ok := h.lookupApp(w, r)
	if !ok {
		return
	}
	principal, ok := h.formPrincipal(w, r)
	if !ok {
		return
	}
	target := app.Target
	_, err := h.locks.Unlock(r.Context(), &target, principal.Actor, principal.Role)
	switch {
	case err == nil:
		seeOther(w, returnPath(r, appPath(app)), "unlocked")
	case errors.Is(err, core.ErrNotFound):
		h.renderFailure(w, r, app, http.StatusNotFound, "Not unlocked: "+app.Name+" is not locked.")
	default:
		h.internalError(w, r, err)
	}
}

func (h *Handler) lockGlobal(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.formPrincipal(w, r)
	if !ok {
		return
	}
	req, form, message := lockRequest(r, principal, nil)
	if message != "" {
		h.renderLocks(w, r, http.StatusBadRequest, message, locksForm{Failed: "global", Global: form})
		return
	}
	if _, err := h.locks.Lock(r.Context(), req); err != nil {
		status, message := lockError(err)
		if status == http.StatusInternalServerError {
			h.internalError(w, r, err)
			return
		}
		h.renderLocks(w, r, status, message, locksForm{Failed: "global", Global: form})
		return
	}
	seeOther(w, locksPath, "global_locked")
}

func (h *Handler) unlockGlobal(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.formPrincipal(w, r)
	if !ok {
		return
	}
	_, err := h.locks.Unlock(r.Context(), nil, principal.Actor, principal.Role)
	switch {
	case err == nil:
		seeOther(w, locksPath, "global_unlocked")
	case errors.Is(err, core.ErrNotFound):
		h.renderLocks(w, r, http.StatusNotFound, "Not unlocked: there is no global lock.", locksForm{})
	default:
		h.internalError(w, r, err)
	}
}
