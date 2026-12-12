package github

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	ownerPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_-]*[A-Za-z0-9])?$`)
	repoPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

type installationEntry struct {
	id          int64
	permissions Permissions
	fetchedAt   time.Time
}

func validateRepository(owner, repo string) error {
	if !ownerPattern.MatchString(owner) {
		return fmt.Errorf("%w: owner %q", ErrInvalidRepository, owner)
	}
	if repo == "." || repo == ".." || !repoPattern.MatchString(repo) {
		return fmt.Errorf("%w: repository %q", ErrInvalidRepository, repo)
	}
	return nil
}

func installationKey(owner, repo string) string {
	return strings.ToLower(owner + "/" + repo)
}

func (a *App) installation(ctx context.Context, owner, repo string) (installationEntry, error) {
	key := installationKey(owner, repo)
	if entry, ok := a.cachedInstallation(key); ok {
		return entry, nil
	}
	return a.lookupFlights.do(ctx, key, func(ctx context.Context) (installationEntry, error) {
		if entry, ok := a.cachedInstallation(key); ok {
			return entry, nil
		}
		return a.lookupInstallation(ctx, key, owner, repo)
	})
}

func (a *App) cachedInstallation(key string) (installationEntry, bool) {
	a.mu.Lock()
	entry, ok := a.installations[key]
	a.mu.Unlock()
	return entry, ok && a.now().Sub(entry.fetchedAt) < installationCacheTTL
}

func (a *App) lookupInstallation(ctx context.Context, key, owner, repo string) (installationEntry, error) {
	var installation struct {
		ID          int64       `json:"id"`
		Permissions Permissions `json:"permissions"`
		SuspendedAt *string     `json:"suspended_at"`
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/installation"
	err := a.appRequest(ctx, http.MethodGet, path, nil, &installation)
	switch {
	case hasStatus(err, http.StatusNotFound):
		a.forgetRepository(key)
		return installationEntry{}, fmt.Errorf("%s/%s: %w", owner, repo, ErrNotInstalled)
	case err != nil:
		return installationEntry{}, fmt.Errorf("look up installation for %s/%s: %w", owner, repo, err)
	case installation.ID <= 0:
		return installationEntry{}, fmt.Errorf("look up installation for %s/%s: response has no installation id", owner, repo)
	case installation.SuspendedAt != nil:
		a.forgetRepository(key)
		return installationEntry{}, fmt.Errorf("%s/%s: installation %d: %w", owner, repo, installation.ID, ErrInstallationSuspended)
	}

	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	for cached, entry := range a.installations {
		if now.Sub(entry.fetchedAt) >= installationCacheTTL {
			delete(a.installations, cached)
		}
	}
	entry := installationEntry{id: installation.ID, permissions: installation.Permissions, fetchedAt: now}
	a.installations[key] = entry
	return entry, nil
}

func (a *App) EvictInstallation(id int64) {
	a.forgetInstallation(id)
}

func (a *App) EvictRepository(owner, repo string) error {
	if err := validateRepository(owner, repo); err != nil {
		return err
	}
	a.forgetRepository(installationKey(owner, repo))
	return nil
}

func (a *App) forgetRepository(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.installations, key)
}

func (a *App) forgetInstallation(id int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for key, entry := range a.installations {
		if entry.id == id {
			delete(a.installations, key)
		}
	}
	for scope := range a.tokens {
		if scope.installationID == id {
			delete(a.tokens, scope)
		}
	}
}
