// Package app wires the components into a running process.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/luongthehoang200/streamwarden/internal/api"
	"github.com/luongthehoang200/streamwarden/internal/detect"
	"github.com/luongthehoang200/streamwarden/internal/perm"
	"github.com/luongthehoang200/streamwarden/internal/policy"
	"github.com/luongthehoang200/streamwarden/internal/queue"
	"github.com/luongthehoang200/streamwarden/internal/store"
	"github.com/luongthehoang200/streamwarden/internal/worker"
)

type Config struct {
	Roles        []string // "api", "worker"
	Addr         string
	DatabaseURL  string
	RedisURL     string
	LivePolicy   string
	ShadowPolicy string
	Tokens       string
	Concurrency  int
	MaxBacklog   int
	RetryAfter   time.Duration
}

// FromEnv reads the configuration; see the README for the variables.
func FromEnv() (Config, error) {
	var errs []error
	str := func(key, def string) string {
		if v := os.Getenv(key); v != "" {
			return v
		}
		return def
	}
	num := func(key string, def int) int {
		n, err := strconv.Atoi(str(key, strconv.Itoa(def)))
		if err != nil || n < 1 {
			errs = append(errs, fmt.Errorf("%s must be a positive integer", key))
		}
		return n
	}
	c := Config{
		Roles:        strings.Split(str("ROLES", "api,worker"), ","),
		Addr:         str("ADDR", "127.0.0.1:8080"),
		DatabaseURL:  str("DATABASE_URL", ""),
		RedisURL:     str("REDIS_URL", ""),
		LivePolicy:   str("LIVE_POLICY", "policies/live.yaml"),
		ShadowPolicy: str("SHADOW_POLICY", "policies/shadow.yaml"),
		Tokens:       str("API_TOKENS", ""),
		Concurrency:  num("WORKER_CONCURRENCY", 64),
		MaxBacklog:   num("MAX_BACKLOG", 100_000),
		RetryAfter:   time.Duration(num("RETRY_AFTER_SECONDS", 15)) * time.Second,
	}
	if c.DatabaseURL == "" || c.RedisURL == "" {
		errs = append(errs, errors.New("DATABASE_URL and REDIS_URL are required"))
	}
	for _, r := range c.Roles {
		if r != "api" && r != "worker" {
			errs = append(errs, fmt.Errorf("unknown role %q in ROLES", r))
		}
	}
	return c, errors.Join(errs...)
}

// Run blocks until ctx is cancelled, then shuts down in order: stop taking
// requests, finish the work in progress, close connections.
func Run(ctx context.Context, c Config) error {
	live, err := policy.Load(c.LivePolicy)
	if err != nil {
		return err
	}
	shadow, err := policy.Load(c.ShadowPolicy)
	if err != nil {
		return err
	}
	var tokens api.Tokens
	if slices.Contains(c.Roles, "api") {
		if tokens, err = api.ParseTokens(c.Tokens); err != nil {
			return fmt.Errorf("API_TOKENS: %w", err)
		}
	}
	opt, err := redis.ParseURL(c.RedisURL)
	if err != nil {
		return fmt.Errorf("REDIS_URL: %w", err)
	}
	opt.PoolSize = c.Concurrency + 16
	rdb := redis.NewClient(opt)
	defer rdb.Close()

	// The permission cache gets its own impatient client. If Redis is slow, going
	// straight to Postgres beats waiting for it.
	fast := *opt
	fast.DialTimeout, fast.ReadTimeout, fast.WriteTimeout = 100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond
	fast.MaxRetries = -1
	cache := redis.NewClient(&fast)
	defer cache.Close()

	q, err := queue.Open(ctx, rdb)
	if err != nil {
		return fmt.Errorf("redis: %w", err)
	}
	st, err := store.Open(ctx, c.DatabaseURL, live.Strikes)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer st.Close()
	perms := perm.New(cache, st)

	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if slices.Contains(c.Roles, "worker") {
		host, _ := os.Hostname()
		w := worker.New(worker.Config{
			Consumer:    fmt.Sprintf("%s-%d", host, os.Getpid()),
			Concurrency: c.Concurrency, RetryAfter: c.RetryAfter, MaxAttempts: 5, DrainTimeout: 10 * time.Second,
		}, q, detect.New(detect.NewMatcher(live.Terms), rdb), live, shadow, st, func(ctx context.Context, userID string) {
			if err := perms.Refresh(ctx, userID); err != nil {
				slog.Warn("permission refresh failed", "err", err)
			}
		})
		wg.Go(func() { w.Run(ctx) })
		wg.Go(func() { worker.Relay(ctx, st, rdb, perms) })
		slog.Info("worker started", "policy", live.Version, "shadow", shadow.Version, "concurrency", c.Concurrency)
	}
	if !slices.Contains(c.Roles, "api") {
		<-ctx.Done()
		return nil
	}

	gate := api.NewGate(q, int64(c.MaxBacklog))
	wg.Go(func() { gate.Run(ctx) })
	srv := &http.Server{
		Handler: (&api.Server{
			Store: st, Queue: q, Perms: perms, Tokens: tokens, Gate: gate, LeaseTime: 10 * time.Minute,
			RedisReady: func(ctx context.Context) error { return rdb.Ping(ctx).Err() },
		}).Handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: 15 * time.Second, IdleTimeout: time.Minute,
	}
	ln, err := net.Listen("tcp", c.Addr)
	if err != nil {
		return err
	}
	slog.Info("api listening", "addr", ln.Addr().String())
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	stopCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	return srv.Shutdown(stopCtx)
}
