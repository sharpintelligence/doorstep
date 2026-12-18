package cli

import (
	"context"
	"log/slog"
	"time"
)

const (
	endedSweepInterval = 5 * time.Minute
	endedSweepWithin   = 7 * 24 * time.Hour
	endedSweepBatch    = 50
)

func sweepEvery(interval time.Duration, sweep func(context.Context)) func(context.Context) error {
	return func(ctx context.Context) error {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			sweep(ctx)
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
			}
		}
	}
}

func warnUnlessStopped(ctx context.Context, logger *slog.Logger, msg string, err error) {
	if ctx.Err() == nil {
		logger.WarnContext(ctx, msg, slog.Any("error", err))
	}
}
