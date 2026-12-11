package api

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/luongthehoang200/streamwarden/internal/metrics"
	"github.com/luongthehoang200/streamwarden/internal/queue"
)

// Gate closes ingestion while the backlog is too large. It samples in the
// background so that requests don't each pay for a Redis call; the limit can be
// overshot by what arrives in one interval.
type Gate struct {
	queue  *queue.Queue
	max    int64
	closed atomic.Bool
}

func NewGate(q *queue.Queue, max int64) *Gate { return &Gate{queue: q, max: max} }

func (g *Gate) Open() bool { return !g.closed.Load() }

func (g *Gate) Sample(ctx context.Context) {
	n, err := g.queue.Backlog(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("backlog check failed", "err", err)
		}
		return // keep the last known state; publishing reports its own errors
	}
	metrics.Backlog.Set(float64(n))
	g.closed.Store(n >= g.max)
}

func (g *Gate) Run(ctx context.Context) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		g.Sample(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
