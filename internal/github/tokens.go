package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type Access string

const (
	AccessRead  Access = "read"
	AccessWrite Access = "write"
)

type Permissions struct {
	Checks       Access `json:"checks,omitempty"`
	Contents     Access `json:"contents,omitempty"`
	Deployments  Access `json:"deployments,omitempty"`
	Metadata     Access `json:"metadata,omitempty"`
	PullRequests Access `json:"pull_requests,omitempty"`
	Statuses     Access `json:"statuses,omitempty"`
	Workflows    Access `json:"workflows,omitempty"`
}

var (
	ReadRepository   = Permissions{Checks: AccessRead, Contents: AccessRead, Metadata: AccessRead, PullRequests: AccessRead, Statuses: AccessRead}
	WriteStatuses    = Permissions{Metadata: AccessRead, Statuses: AccessWrite}
	WriteDeployments = Permissions{Deployments: AccessWrite, Metadata: AccessRead}
	WriteGitOps      = Permissions{Contents: AccessWrite, Metadata: AccessRead, PullRequests: AccessWrite}
	WriteWorkflows   = Permissions{Contents: AccessWrite, Metadata: AccessRead, PullRequests: AccessWrite, Workflows: AccessWrite}
)

func (p Permissions) within(granted Permissions) Permissions {
	if granted == (Permissions{}) {
		return p
	}
	return Permissions{
		Checks:       p.Checks.within(granted.Checks),
		Contents:     p.Contents.within(granted.Contents),
		Deployments:  p.Deployments.within(granted.Deployments),
		Metadata:     p.Metadata.within(granted.Metadata),
		PullRequests: p.PullRequests.within(granted.PullRequests),
		Statuses:     p.Statuses.within(granted.Statuses),
		Workflows:    p.Workflows.within(granted.Workflows),
	}
}

func (a Access) within(granted Access) Access {
	switch {
	case a == "" || granted == "":
		return ""
	case a == AccessRead || granted == AccessRead:
		return AccessRead
	}
	return a
}

type tokenScope struct {
	installationID int64
	repository     string
	permissions    Permissions
}

type tokenEntry struct {
	value     string
	expiresAt time.Time
}

func (a *App) installationToken(ctx context.Context, scope tokenScope) (string, error) {
	if value, ok := a.cachedToken(scope); ok {
		return value, nil
	}
	return a.tokenFlights.do(ctx, scope, func(ctx context.Context) (string, error) {
		if value, ok := a.cachedToken(scope); ok {
			return value, nil
		}
		value, expiresAt, err := a.mintToken(ctx, scope)
		if err != nil {
			return "", err
		}
		a.mu.Lock()
		a.tokens[scope] = tokenEntry{value: value, expiresAt: expiresAt}
		a.mu.Unlock()
		return value, nil
	})
}

func (a *App) cachedToken(scope tokenScope) (string, bool) {
	a.mu.Lock()
	entry, ok := a.tokens[scope]
	a.mu.Unlock()
	return entry.value, ok && a.now().Before(entry.expiresAt.Add(-tokenRefreshMargin))
}

type tokenRequest struct {
	Repositories []string    `json:"repositories,omitempty"`
	Permissions  Permissions `json:"permissions"`
}

func (a *App) mintToken(ctx context.Context, scope tokenScope) (string, time.Time, error) {
	req := tokenRequest{Repositories: []string{scope.repository}, Permissions: scope.permissions}
	token, expiresAt, err := a.requestToken(ctx, scope.installationID, req)
	if hasStatus(err, http.StatusUnprocessableEntity) {
		a.logger.WarnContext(ctx, "github refused a token for one repository; minting one for the installation's repositories with the same permissions",
			slog.Int64("installation_id", scope.installationID),
			slog.String("repository", scope.repository),
			slog.Any("error", err),
		)
		req.Repositories = nil
		token, expiresAt, err = a.requestToken(ctx, scope.installationID, req)
		if hasStatus(err, http.StatusUnprocessableEntity) {
			a.forgetInstallation(scope.installationID)
		}
	}
	if err != nil {
		return "", time.Time{}, err
	}
	a.logger.DebugContext(ctx, "minted github installation token",
		slog.Int64("installation_id", scope.installationID),
		slog.Any("repositories", req.Repositories),
		slog.Any("permissions", req.Permissions),
		slog.Time("expires_at", expiresAt),
	)
	return token, expiresAt, nil
}

func (a *App) requestToken(ctx context.Context, id int64, req tokenRequest) (string, time.Time, error) {
	var minted struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := "/app/installations/" + strconv.FormatInt(id, 10) + "/access_tokens"
	err := a.appRequest(ctx, http.MethodPost, path, req, &minted)
	switch {
	case hasStatus(err, http.StatusNotFound):
		a.forgetInstallation(id)
		return "", time.Time{}, fmt.Errorf("installation %d: %w", id, ErrNotInstalled)
	case isSuspended(err):
		a.forgetInstallation(id)
		return "", time.Time{}, fmt.Errorf("installation %d: %w: %w", id, ErrInstallationSuspended, err)
	case err != nil:
		return "", time.Time{}, fmt.Errorf("mint token for installation %d: %w", id, err)
	case minted.Token == "":
		return "", time.Time{}, fmt.Errorf("mint token for installation %d: response has no token", id)
	case minted.ExpiresAt.IsZero():
		return "", time.Time{}, fmt.Errorf("mint token for installation %d: response has no expires_at", id)
	}
	return minted.Token, minted.ExpiresAt, nil
}

func isSuspended(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) &&
		apiErr.StatusCode == http.StatusForbidden &&
		strings.Contains(strings.ToLower(apiErr.Message), "suspended")
}

func (a *App) invalidateToken(scope tokenScope, value string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if entry, ok := a.tokens[scope]; ok && entry.value == value {
		delete(a.tokens, scope)
	}
}
