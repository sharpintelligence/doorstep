package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	DefaultOpenWait   = 60 * time.Second
	openWaitBaseDelay = 500 * time.Millisecond
	openWaitMaxDelay  = 5 * time.Second
)

var transientSQLStates = []string{"57P03", "53300", "08000", "08001", "08003", "08006"}

type Wait struct {
	Timeout time.Duration
	Logger  *slog.Logger
	Now     func() time.Time
	Sleep   func(ctx context.Context, d time.Duration) error
}

func OpenWaiting(ctx context.Context, databaseURL string, w Wait) (*Store, error) {
	return w.open(ctx, func(ctx context.Context) (*Store, error) {
		return Open(ctx, databaseURL)
	})
}

func (w Wait) withDefaults() Wait {
	if w.Timeout <= 0 {
		w.Timeout = DefaultOpenWait
	}
	if w.Logger == nil {
		w.Logger = slog.New(slog.DiscardHandler)
	}
	if w.Now == nil {
		w.Now = time.Now
	}
	if w.Sleep == nil {
		w.Sleep = sleep
	}
	return w
}

func (w Wait) open(ctx context.Context, open func(context.Context) (*Store, error)) (*Store, error) {
	w = w.withDefaults()
	deadline := w.Now().Add(w.Timeout)
	delay := openWaitBaseDelay
	for attempt := 1; ; attempt++ {
		st, err := open(ctx)
		if err == nil {
			return st, nil
		}
		if ctx.Err() != nil || !transientOpenError(err) {
			return nil, err
		}
		remaining := deadline.Sub(w.Now())
		if remaining <= 0 {
			return nil, fmt.Errorf("gave up after %d attempts over %s: %w", attempt, w.Timeout, err)
		}
		wait := min(delay, remaining)
		w.Logger.InfoContext(ctx, "waiting for database",
			slog.Int("attempt", attempt),
			slog.Duration("retry_in", wait),
			slog.String("error", err.Error()))
		if serr := w.Sleep(ctx, wait); serr != nil {
			return nil, fmt.Errorf("%w; stopped waiting: %w", err, serr)
		}
		delay = min(2*delay, openWaitMaxDelay)
	}
}

func transientOpenError(err error) bool {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return slices.Contains(transientSQLStates, pgErr.Code)
	}
	if errors.Is(err, ErrInvalidDatabaseURL) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok && (opErr.Op == "remote error" || opErr.Op == "local error") {
		return false
	}
	_, ok := errors.AsType[net.Error](err)
	return ok
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
