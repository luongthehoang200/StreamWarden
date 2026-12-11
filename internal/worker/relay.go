package worker

import (
	"context"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/luongthehoang200/streamwarden/internal/perm"
	"github.com/luongthehoang200/streamwarden/internal/store"
)

// AccountStream carries account changes to other services: notify the user, cut
// a running stream, and so on.
const AccountStream = "account-events"

// Relay publishes the outbox until ctx is cancelled.
func Relay(ctx context.Context, s *store.Store, rdb redis.UniversalClient, perms *perm.Service) {
	const batch = 100
	for ctx.Err() == nil {
		n, err := s.DrainOutbox(ctx, batch, func(msgs []store.Message) error {
			pipe := rdb.TxPipeline()
			for _, m := range msgs {
				if err := perms.Refresh(ctx, m.UserID); err != nil {
					return err
				}
				pipe.XAdd(ctx, &redis.XAddArgs{
					Stream: AccountStream, MaxLen: 100_000, Approx: true,
					Values: []any{"kind", m.Kind, "payload", []byte(m.Payload)},
				})
			}
			_, err := pipe.Exec(ctx)
			return err
		})
		if err != nil && ctx.Err() == nil {
			slog.Error("outbox relay failed", "err", err)
		}
		if err != nil || n < batch {
			sleep(ctx, 250*time.Millisecond)
		}
	}
}
