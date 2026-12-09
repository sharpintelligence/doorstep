package cli

import (
	"context"
	"time"
)

const endedSweepInterval = 5 * time.Minute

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
