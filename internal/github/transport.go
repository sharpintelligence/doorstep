package github

import (
	"fmt"
	"net/http"
	"net/url"
)

type pinnedTransport struct {
	origin *url.URL
	base   http.RoundTripper
}

func (t *pinnedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := checkOrigin(req, t.origin); err != nil {
		return nil, err
	}
	return t.base.RoundTrip(req)
}

type installationTransport struct {
	app   *App
	scope tokenScope
	base  http.RoundTripper
}

func (t *installationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := checkOrigin(req, t.app.baseURL); err != nil {
		return nil, err
	}
	if req.Method == http.MethodGet {
		return t.read(req)
	}
	defer t.app.writes.bump(t.scope.repo())
	return t.send(req, "")
}

func (t *installationTransport) send(req *http.Request, etag string) (*http.Response, error) {
	if err := t.app.limits.held(t.scope.installationID, t.app.now()); err != nil {
		closeRequestBody(req)
		return nil, err
	}
	token, err := t.app.installationToken(req.Context(), t.scope)
	if err != nil {
		closeRequestBody(req)
		return nil, err
	}
	authed := req.Clone(req.Context())
	t.app.setHeaders(authed, token)
	if etag != "" {
		authed.Header.Set("If-None-Match", etag)
	}
	resp, err := t.base.RoundTrip(authed)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		t.app.invalidateToken(t.scope, token)
	}
	t.app.observeRateLimit(req.Context(), t.scope.installationID, resp)
	return resp, nil
}

func checkOrigin(req *http.Request, origin *url.URL) error {
	if sameOrigin(req.URL, origin) {
		return nil
	}
	closeRequestBody(req)
	return fmt.Errorf("%w: %s://%s", ErrForeignHost, req.URL.Scheme, req.URL.Host)
}

func closeRequestBody(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}
