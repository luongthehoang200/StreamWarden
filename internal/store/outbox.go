package store

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
)

type Message struct {
	ID      int64
	Kind    string
	UserID  string
	Payload json.RawMessage
}

// DrainOutbox passes a batch to publish and deletes it once publish succeeds. A
// crash in between publishes the batch again, so delivery is at-least-once;
// consumers can drop stale messages by account_version. Relays on different
// replicas skip each other's rows.
func (s *Store) DrainOutbox(ctx context.Context, limit int, publish func([]Message) error) (n int, err error) {
	err = s.tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT id, kind, user_id, payload FROM outbox ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
		if err != nil {
			return err
		}
		batch, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Message])
		if err != nil || len(batch) == 0 {
			return err
		}
		if err := publish(batch); err != nil {
			return err
		}
		ids := make([]int64, len(batch))
		for i, m := range batch {
			ids[i] = m.ID
		}
		n = len(batch)
		_, err = tx.Exec(ctx, `DELETE FROM outbox WHERE id = ANY($1)`, ids)
		return err
	})
	return n, err
}
