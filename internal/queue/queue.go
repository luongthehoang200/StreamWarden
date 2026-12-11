// Package queue is a durable, at-least-once work queue on Redis Streams, with
// retries for crashed consumers and a dead-letter stream for poison messages.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/luongthehoang200/streamwarden/internal/event"
)

const (
	stream = "events"
	group  = "moderation"
	dead   = "events:dead"
)

type Queue struct {
	rdb redis.UniversalClient
}

// Delivery is one message handed to this consumer.
type Delivery struct {
	ID       string
	Body     string
	Attempts int64 // including this one
}

func Open(ctx context.Context, rdb redis.UniversalClient) (*Queue, error) {
	q := &Queue{rdb}
	return q, q.createGroup(ctx)
}

func (q *Queue) createGroup(ctx context.Context) error {
	err := q.rdb.XGroupCreateMkStream(ctx, stream, group, "0").Err()
	if err != nil && strings.HasPrefix(err.Error(), "BUSYGROUP") {
		return nil
	}
	return err
}

// Publish adds all the events or none of them.
func (q *Queue) Publish(ctx context.Context, events []event.Event) error {
	pipe := q.rdb.TxPipeline()
	for _, e := range events {
		body, err := json.Marshal(e)
		if err != nil {
			return err
		}
		pipe.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: []any{"e", body}})
	}
	_, err := pipe.Exec(ctx)
	return err
}

// Read waits up to block for new messages.
func (q *Queue) Read(ctx context.Context, consumer string, max int, block time.Duration) ([]Delivery, error) {
	res, err := q.rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: group, Consumer: consumer, Streams: []string{stream, ">"}, Count: int64(max), Block: block,
	}).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		if strings.HasPrefix(err.Error(), "NOGROUP") { // Redis came back empty
			return nil, q.createGroup(ctx)
		}
		return nil, err
	}
	var out []Delivery
	for _, s := range res {
		for _, m := range s.Messages {
			out = append(out, delivery(m, 1))
		}
	}
	return out, nil
}

// Reclaim takes over messages whose consumer has sat on them for at least idle:
// it crashed, or processing failed. This is also the retry path.
func (q *Queue) Reclaim(ctx context.Context, consumer string, max int, idle time.Duration) ([]Delivery, error) {
	pending, err := q.rdb.XPendingExt(ctx, &redis.XPendingExtArgs{
		Stream: stream, Group: group, Idle: idle, Start: "-", End: "+", Count: int64(max),
	}).Result()
	if err != nil || len(pending) == 0 {
		return nil, err
	}
	ids := make([]string, len(pending))
	attempts := make(map[string]int64, len(pending))
	for i, p := range pending {
		ids[i] = p.ID
		attempts[p.ID] = p.RetryCount + 1
	}
	// XCLAIM checks idle again and resets it, so when two consumers race for the
	// same message only one of them gets it.
	msgs, err := q.rdb.XClaim(ctx, &redis.XClaimArgs{
		Stream: stream, Group: group, Consumer: consumer, MinIdle: idle, Messages: ids,
	}).Result()
	if err != nil {
		return nil, err
	}
	out := make([]Delivery, len(msgs))
	for i, m := range msgs {
		out[i] = delivery(m, attempts[m.ID])
	}
	return out, nil
}

// Ack removes a finished message. Deleting it as well, instead of trimming the
// stream by length, means unprocessed messages can never be trimmed away, and
// the stream's length is exactly the backlog.
func (q *Queue) Ack(ctx context.Context, id string) error {
	_, err := q.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.XAck(ctx, stream, group, id)
		p.XDel(ctx, stream, id)
		return nil
	})
	return err
}

// Bury moves a message to the dead-letter stream for a human to look at.
func (q *Queue) Bury(ctx context.Context, d Delivery, reason string) error {
	_, err := q.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.XAdd(ctx, &redis.XAddArgs{Stream: dead, Values: []any{"e", d.Body, "reason", reason}})
		p.XAck(ctx, stream, group, d.ID)
		p.XDel(ctx, stream, d.ID)
		return nil
	})
	return err
}

// Backlog counts messages not yet processed, including those in progress.
func (q *Queue) Backlog(ctx context.Context) (int64, error) { return q.rdb.XLen(ctx, stream).Result() }

func (q *Queue) DeadCount(ctx context.Context) (int64, error) { return q.rdb.XLen(ctx, dead).Result() }

// RetryDead puts up to max dead messages back on the main stream, typically after
// a fix has been deployed.
func (q *Queue) RetryDead(ctx context.Context, max int) (int, error) {
	msgs, err := q.rdb.XRangeN(ctx, dead, "-", "+", int64(max)).Result()
	if err != nil || len(msgs) == 0 {
		return 0, err
	}
	_, err = q.rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		for _, m := range msgs {
			p.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: []any{"e", m.Values["e"]}})
			p.XDel(ctx, dead, m.ID)
		}
		return nil
	})
	return len(msgs), err
}

func delivery(m redis.XMessage, attempts int64) Delivery {
	body, _ := m.Values["e"].(string)
	return Delivery{ID: m.ID, Body: body, Attempts: attempts}
}
