package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/sharpintelligence/doorstep/internal/core"
	"github.com/sharpintelligence/doorstep/internal/store"
)

var (
	ErrUnauthenticated  = errors.New("unauthenticated")
	ErrInvalidTokenName = core.ErrInvalidTokenName
)

type Tokens struct {
	repo       Repository
	logger     *slog.Logger
	configured []*configuredToken
}

type CreateTokenInput struct {
	Name      string
	Role      core.Role
	ExpiresIn time.Duration
	By        Requester
}

func NewTokens(repo Repository, logger *slog.Logger, configured ...ConfiguredToken) *Tokens {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Tokens{repo: repo, logger: logger, configured: newConfiguredTokens(configured)}
}

func ValidateTokenName(name string) error {
	return core.ValidateTokenName(name)
}

func (t *Tokens) Create(ctx context.Context, in CreateTokenInput) (string, store.APIToken, error) {
	var errs []error
	errs = append(errs, ValidateTokenName(in.Name))
	if t.configuredNamed(in.Name) != nil {
		errs = append(errs, fmt.Errorf("%w: %q is in api_tokens", ErrTokenNameConfigured, in.Name))
	}
	if !in.Role.Valid() {
		errs = append(errs, fmt.Errorf("%w %q", core.ErrUnknownRole, in.Role))
	}
	if in.ExpiresIn < 0 {
		errs = append(errs, fmt.Errorf("expiry must not be negative, got %s", in.ExpiresIn))
	}
	if err := in.By.Actor.Validate(); err != nil {
		errs = append(errs, fmt.Errorf("creator: %w", err))
	}
	if err := errors.Join(errs...); err != nil {
		return "", store.APIToken{}, err
	}

	raw, hash := newAPIToken()
	var created store.APIToken
	err := t.repo.InTx(ctx, func(tx Repository) error {
		var err error
		created, err = tx.CreateAPIToken(ctx, store.NewAPIToken{
			Name:      in.Name,
			Hash:      hash,
			Role:      in.Role,
			CreatedBy: in.By.Actor.String(),
			TTL:       in.ExpiresIn,
		})
		if err != nil {
			return err
		}
		detail := map[string]any{"token": created.Name, "role": created.Role}
		if created.ExpiresAt != nil {
			detail["expires_at"] = created.ExpiresAt.UTC().Format(time.RFC3339)
		}
		return tx.RecordAudit(ctx, core.AuditEntry{Actor: in.By.Actor, Action: core.AuditTokenCreate, Detail: in.By.auditDetail(detail)})
	})
	if err != nil {
		return "", store.APIToken{}, err
	}
	return raw, created, nil
}

func (t *Tokens) List(ctx context.Context) ([]store.APIToken, error) {
	return t.repo.ListAPITokens(ctx)
}

func (t *Tokens) Revoke(ctx context.Context, name string, by Requester) error {
	if err := by.Actor.Validate(); err != nil {
		return fmt.Errorf("revoker: %w", err)
	}
	return t.repo.InTx(ctx, func(tx Repository) error {
		revoked, err := tx.RevokeAPIToken(ctx, name)
		if err != nil {
			return err
		}
		return tx.RecordAudit(ctx, core.AuditEntry{
			Actor:  by.Actor,
			Action: core.AuditTokenRevoke,
			Detail: by.auditDetail(map[string]any{"token": revoked.Name, "role": revoked.Role}),
		})
	})
}

func (t *Tokens) Authenticate(ctx context.Context, raw string) (Principal, error) {
	if !wellFormedToken(raw) {
		return Principal{}, ErrUnauthenticated
	}
	hash := hashSecret(raw)
	token, err := t.repo.FindAPITokenByHash(ctx, hash)
	switch {
	case err == nil && t.configuredNamed(token.Name) == nil:
		if err := t.repo.TouchAPIToken(ctx, token.ID); err != nil {
			t.logger.WarnContext(ctx, "recording api token use failed", slog.String("token", token.Name), slog.Any("error", err))
		}
		return Principal{
			Actor:  core.Actor{Kind: core.ActorToken, ID: token.Name, Name: token.Name},
			Role:   token.Role,
			Method: MethodToken,
		}, nil
	case err != nil && !errors.Is(err, core.ErrNotFound):
		return Principal{}, err
	}
	if p, ok := t.authenticateConfigured(ctx, hash); ok {
		return p, nil
	}
	return Principal{}, ErrUnauthenticated
}

// APITokenRole returns the role of an active token, or core.ErrNotFound. A configured token is active while its hash file is valid.
func (t *Tokens) APITokenRole(ctx context.Context, name string) (core.Role, error) {
	if c := t.configuredNamed(name); c != nil {
		if _, ok := t.configuredHash(ctx, c); ok {
			return c.Role, nil
		}
		return "", fmt.Errorf("configured api token %s: %w", name, core.ErrNotFound)
	}
	return t.repo.APITokenRole(ctx, name)
}

func mustJSON(v map[string]any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("auth: encode audit detail: %v", err))
	}
	return data
}
