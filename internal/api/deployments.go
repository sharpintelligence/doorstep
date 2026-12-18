package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

const (
	paramEnvironment = "environment"
	paramState       = "state"
	paramKind        = "kind"
	paramCommit      = "commit"
	paramDigest      = "digest"
	paramLimit       = "limit"
	paramCursor      = "cursor"
)

const (
	appDeploymentsPath = Prefix + "apps/{app}/deployments"
	appDeploymentPath  = Prefix + "apps/{app}/deployments/{number}"
	deploymentPath     = Prefix + "deployments/{id}"
)

func deploymentLocation(d core.Deployment) string {
	location := Prefix + strings.TrimPrefix(core.DeploymentPath(d.Target.App, d.Number), "/")
	if d.Target.Environment != core.DefaultEnvironment {
		location += "?" + url.Values{paramEnvironment: {d.Target.Environment}}.Encode()
	}
	return location
}

func (a *api) registerHistory(mux *http.ServeMux) {
	mux.HandleFunc("GET "+appDeploymentsPath, a.listAppDeployments)
	allowed := []string{http.MethodGet, http.MethodHead}
	if a.deploysEnabled() {
		allowed = append(allowed, http.MethodPost)
	}
	mux.HandleFunc(appDeploymentsPath, methodNotAllowed(allowed...))
	mux.HandleFunc("GET "+appDeploymentPath, a.getAppDeployment)
	mux.HandleFunc(appDeploymentPath, methodNotAllowed(http.MethodGet, http.MethodHead))
	mux.HandleFunc("GET "+deploymentPath, a.getDeployment)
	mux.HandleFunc(deploymentPath, methodNotAllowed(http.MethodGet, http.MethodHead))
}

var listParams = []string{paramEnvironment, paramState, paramKind, paramCommit, paramDigest, paramLimit, paramCursor}

func (a *api) listAppDeployments(w http.ResponseWriter, r *http.Request) {
	filter, err := parseListFilter(r.PathValue("app"), r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, codeInvalidRequest, err.Error())
		return
	}
	page, err := a.history.ListDeployments(r.Context(), filter)
	if err != nil {
		a.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, newDeploymentList(page))
}

func (a *api) getDeployment(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusBadRequest, codeInvalidRequest, "deployment id must be a positive integer")
		return
	}
	if len(r.URL.Query()) > 0 {
		writeError(w, http.StatusBadRequest, codeInvalidRequest, "this endpoint takes no query parameters")
		return
	}
	a.writeDeploymentDetail(w, r, id, fmt.Sprintf("deployment %d not found", id))
}

func (a *api) getAppDeployment(w http.ResponseWriter, r *http.Request) {
	d, ok := a.appDeployment(w, r, paramEnvironment)
	if !ok {
		return
	}
	a.writeDeploymentDetail(w, r, d.ID, "deployment "+d.Number.Ref()+" of "+d.Target.App+" not found")
}

func (a *api) appDeployment(w http.ResponseWriter, r *http.Request, allowed ...string) (core.Deployment, bool) {
	number, err := parseNumber(r.PathValue("number"))
	if err != nil {
		writeError(w, http.StatusBadRequest, codeInvalidRequest, "deployment number must be a positive integer")
		return core.Deployment{}, false
	}
	target, err := appTarget(r.PathValue("app"), r.URL.Query(), allowed...)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeInvalidRequest, err.Error())
		return core.Deployment{}, false
	}
	d, err := a.history.GetDeploymentByNumber(r.Context(), target, number)
	if errors.Is(err, core.ErrNotFound) {
		writeError(w, http.StatusNotFound, codeNotFound, "deployment "+number.Ref()+" of "+target.App+" not found")
		return core.Deployment{}, false
	}
	if err != nil {
		a.internalError(w, r, err)
		return core.Deployment{}, false
	}
	return d, true
}

func appTarget(app string, q url.Values, allowed ...string) (core.Target, error) {
	if strings.TrimSpace(app) == "" {
		return core.Target{}, errors.New("app must not be blank")
	}
	for name := range q {
		if !slices.Contains(allowed, name) {
			if len(allowed) == 0 {
				return core.Target{}, errors.New("this endpoint takes no query parameters")
			}
			return core.Target{}, fmt.Errorf("unknown query parameter %q", name)
		}
	}
	target := core.AppTarget(app)
	if q.Has(paramEnvironment) {
		if len(q[paramEnvironment]) > 1 {
			return core.Target{}, fmt.Errorf("query parameter %q may only be given once", paramEnvironment)
		}
		target.Environment = q.Get(paramEnvironment)
		if strings.TrimSpace(target.Environment) == "" {
			return core.Target{}, errors.New("environment must not be blank")
		}
	}
	return target, nil
}

func (a *api) writeDeploymentDetail(w http.ResponseWriter, r *http.Request, id core.DeploymentID, notFound string) {
	h, err := a.history.GetDeploymentHistory(r.Context(), id)
	if errors.Is(err, core.ErrNotFound) {
		writeError(w, http.StatusNotFound, codeNotFound, notFound)
		return
	}
	if err != nil {
		a.internalError(w, r, err)
		return
	}
	detail := newDeploymentDetail(h)
	if a.queue != nil {
		detail.WaitingFor = newQueueWait(a.queue.DeploymentWait(r.Context(), h.Deployment))
	}
	detail.PullRequest = a.mergedPullRequest(r.Context(), h.Deployment)
	writeJSON(w, http.StatusOK, detail)
}

func parseListFilter(app string, q url.Values) (store.DeploymentFilter, error) {
	if strings.TrimSpace(app) == "" {
		return store.DeploymentFilter{}, errors.New("app must not be blank")
	}
	if err := checkListParams(q); err != nil {
		return store.DeploymentFilter{}, err
	}

	f := store.DeploymentFilter{App: app}
	if q.Has(paramEnvironment) {
		f.Environment = q.Get(paramEnvironment)
		if strings.TrimSpace(f.Environment) == "" {
			return store.DeploymentFilter{}, errors.New("environment must not be blank")
		}
	}

	states, err := parseList(q, paramState, core.ParseState)
	if err != nil {
		return store.DeploymentFilter{}, err
	}
	f.States = states

	kinds, err := parseList(q, paramKind, func(s string) (core.Kind, error) {
		if k := core.Kind(s); k.Valid() {
			return k, nil
		}
		return "", fmt.Errorf("unknown deployment kind %q", s)
	})
	if err != nil {
		return store.DeploymentFilter{}, err
	}
	f.Kinds = kinds

	if q.Has(paramCommit) {
		f.CommitSHA = q.Get(paramCommit)
		if err := core.ValidateCommitSHA(f.CommitSHA); err != nil {
			return store.DeploymentFilter{}, err
		}
	}

	if q.Has(paramDigest) {
		f.Digest = core.Digest(q.Get(paramDigest))
		if err := f.Digest.Validate(); err != nil {
			return store.DeploymentFilter{}, err
		}
	}

	if err := parsePage(q, &f); err != nil {
		return store.DeploymentFilter{}, err
	}
	return f, nil
}

func checkListParams(q url.Values) error {
	for name := range q {
		if !slices.Contains(listParams, name) {
			return fmt.Errorf("unknown query parameter %q", name)
		}
	}
	for _, name := range []string{paramEnvironment, paramCommit, paramDigest, paramLimit, paramCursor} {
		if len(q[name]) > 1 {
			return fmt.Errorf("query parameter %q may only be given once", name)
		}
	}
	return nil
}

func parsePage(q url.Values, f *store.DeploymentFilter) error {
	if q.Has(paramLimit) {
		limit, err := strconv.Atoi(q.Get(paramLimit))
		if err != nil || limit < 1 || limit > store.MaxPageSize {
			return fmt.Errorf("limit must be an integer from 1 to %d", store.MaxPageSize)
		}
		f.Limit = limit
	}
	if q.Has(paramCursor) {
		before, err := parseID(q.Get(paramCursor))
		if err != nil {
			return errors.New("cursor must be a next_cursor value from a previous page")
		}
		f.Before = before
	}
	return nil
}

func parseList[T comparable](q url.Values, name string, parse func(string) (T, error)) ([]T, error) {
	var out []T
	for _, value := range q[name] {
		for part := range strings.SplitSeq(value, ",") {
			if part == "" {
				return nil, fmt.Errorf("query parameter %q has an empty value", name)
			}
			v, err := parse(part)
			if err != nil {
				return nil, err
			}
			if !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
	}
	return out, nil
}

func parseNumber(s string) (core.DeploymentNumber, error) {
	id, err := parseID(s)
	return core.DeploymentNumber(id), err
}

func parseID(s string) (core.DeploymentID, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != s {
		return 0, fmt.Errorf("invalid id %q", s)
	}
	return core.DeploymentID(id), nil
}
