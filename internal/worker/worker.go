// Package worker consumes the queue: detect, evaluate both policies, apply.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/luongthehoang200/streamwarden/internal/detect"
	"github.com/luongthehoang200/streamwarden/internal/event"
	"github.com/luongthehoang200/streamwarden/internal/metrics"
	"github.com/luongthehoang200/streamwarden/internal/policy"
	"github.com/luongthehoang200/streamwarden/internal/queue"
	"github.com/luongthehoang200/streamwarden/internal/store"
)

type Config struct {
	Consumer     string        // unique per process
	Concurrency  int           // events processed at once
	RetryAfter   time.Duration // how long a message may sit unacknowledged
	MaxAttempts  int64         // then it goes to the dead-letter stream
	DrainTimeout time.Duration // how long shutdown waits for work in progress
}

type Detector interface {
	Detect(context.Context, event.Event) ([]detect.Signal, error)
}

type Worker struct {
	cfg          Config
	queue        *queue.Queue
	detector     Detector
	live, shadow *policy.Policy
	store        *store.Store
	// onChange is told when an account's permissions changed. It is only a
	// latency optimisation: the outbox delivers the same news reliably.
	onChange func(ctx context.Context, userID string)
}

func New(cfg Config, q *queue.Queue, d Detector, live, shadow *policy.Policy, s *store.Store, onChange func(context.Context, string)) *Worker {
	return &Worker{cfg, q, d, live, shadow, s, onChange}
}

// Run processes messages until ctx is cancelled, then finishes what it has
// already taken. Whatever does not finish in time stays unacknowledged, and
// another worker picks it up.
func (w *Worker) Run(ctx context.Context) {
	// Unbuffered: a message is taken from Redis only when someone can start on it
	// soon, so messages don't age in memory while other workers are idle.
	work := make(chan queue.Delivery)

	var sources sync.WaitGroup
	sources.Go(func() { w.read(ctx, work) })
	sources.Go(func() { w.reclaim(ctx, work) })

	// Processing must outlive ctx to finish cleanly, but not forever.
	procCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(w.cfg.DrainTimeout, cancel) })
	defer stop()

	var procs sync.WaitGroup
	for range w.cfg.Concurrency {
		procs.Go(func() {
			for d := range work {
				w.handle(procCtx, d)
			}
		})
	}
	sources.Wait()
	close(work)
	procs.Wait()
}

func (w *Worker) read(ctx context.Context, work chan<- queue.Delivery) {
	for ctx.Err() == nil {
		batch, err := w.queue.Read(ctx, w.cfg.Consumer, w.cfg.Concurrency, time.Second)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("queue read failed", "err", err)
				sleep(ctx, time.Second)
			}
			continue
		}
		for _, d := range batch {
			work <- d // never dropped: processors run until this channel closes
		}
	}
}

func (w *Worker) reclaim(ctx context.Context, work chan<- queue.Delivery) {
	for sleep(ctx, w.cfg.RetryAfter/2) {
		for ctx.Err() == nil {
			batch, err := w.queue.Reclaim(ctx, w.cfg.Consumer, w.cfg.Concurrency, w.cfg.RetryAfter)
			if err != nil && ctx.Err() == nil {
				slog.Error("queue reclaim failed", "err", err)
			}
			if len(batch) == 0 {
				break
			}
			slog.Info("took over unfinished messages", "count", len(batch))
			for _, d := range batch {
				work <- d
			}
		}
	}
}

// errPoison marks messages that can never succeed, so retrying is pointless.
var errPoison = errors.New("unprocessable message")

func (w *Worker) handle(ctx context.Context, d queue.Delivery) {
	action, err := w.process(ctx, d)
	switch {
	case err == nil:
		metrics.Processed.WithLabelValues(string(action)).Inc()
		err = w.queue.Ack(ctx, d.ID) // if this fails, the redelivery is a no-op
	case errors.Is(err, errPoison) || d.Attempts >= w.cfg.MaxAttempts:
		slog.Error("dead-lettering message", "id", d.ID, "attempts", d.Attempts, "err", err)
		metrics.Processed.WithLabelValues("dead").Inc()
		err = w.queue.Bury(ctx, d, err.Error())
	default:
		// Leave it unacknowledged. Reclaim retries it after RetryAfter, which also
		// acts as the backoff.
		slog.Warn("processing failed, will retry", "id", d.ID, "attempt", d.Attempts, "err", err)
		metrics.Processed.WithLabelValues("retry").Inc()
		return
	}
	if err != nil {
		slog.Error("queue update failed", "id", d.ID, "err", err)
	}
}

func (w *Worker) process(ctx context.Context, d queue.Delivery) (action policy.Action, err error) {
	// One message that trips a bug must not take down the other goroutines. It
	// is retried, and dead-lettered if it keeps panicking.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()

	var e event.Event
	if err := json.Unmarshal([]byte(d.Body), &e); err != nil {
		return "", fmt.Errorf("%w: %v", errPoison, err)
	}
	if err := e.Validate(); err != nil {
		return "", fmt.Errorf("%w: %v", errPoison, err)
	}
	signals, err := w.detector.Detect(ctx, e)
	if err != nil {
		return "", err
	}
	live, shadow := w.live.Evaluate(signals), w.shadow.Evaluate(signals)
	if live.Action != policy.Allow || shadow.Action != policy.Allow {
		// Most events are fine and stop before here, so they cost no Postgres write.
		changed, err := w.store.Apply(ctx, store.Decision{
			Event: e, Signals: signals, Live: live, Shadow: shadow,
			LiveVersion: w.live.Version, ShadowVersion: w.shadow.Version,
		})
		if err != nil {
			return "", err
		}
		if changed {
			w.onChange(ctx, e.UserID)
		}
	}
	metrics.DecisionSeconds.Observe(time.Since(e.ReceivedAt).Seconds())
	return live.Action, nil
}

// sleep returns false if ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
