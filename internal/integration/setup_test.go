// Package integration tests the components together against real Postgres, and
// against Redis or miniredis (see package testenv).
package integration

import (
	"context"
	"fmt"
	"log"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/luongthehoang200/streamwarden/internal/detect"
	"github.com/luongthehoang200/streamwarden/internal/event"
	"github.com/luongthehoang200/streamwarden/internal/policy"
	"github.com/luongthehoang200/streamwarden/internal/store"
	"github.com/luongthehoang200/streamwarden/internal/testenv"
)

var env *testenv.Env

func TestMain(m *testing.M) {
	var err error
	if env, err = testenv.Start(); err != nil {
		log.Fatal(err)
	}
	code := m.Run()
	env.Close()
	os.Exit(code)
}

var strikes = policy.Strikes{TTL: 90 * 24 * time.Hour, Ladder: []policy.Step{
	{Points: 1, Name: "warning"},
	{Points: 3, Name: "mute", Blocks: []string{policy.Comment}, Duration: 24 * time.Hour},
	{Points: 6, Name: "suspend", Blocks: []string{policy.Comment, policy.GoLive}, Duration: 168 * time.Hour},
	{Points: 10, Name: "ban", Blocks: []string{policy.Comment, policy.GoLive}},
}}

type fixture struct {
	*testing.T
	ctx   context.Context
	store *store.Store
	db    *pgxpool.Pool // for looking behind the store's back
	rdb   *redis.Client
}

// setup returns empty databases.
func setup(t *testing.T, rules policy.Strikes) *fixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	f := &fixture{T: t, ctx: ctx}

	db, err := pgxpool.New(ctx, env.DatabaseURL)
	f.must(err)
	t.Cleanup(db.Close)
	f.db = db
	_, err = db.Exec(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public`)
	f.must(err)
	f.store, err = store.Open(ctx, env.DatabaseURL, rules)
	f.must(err)
	t.Cleanup(f.store.Close)

	opt, err := redis.ParseURL(env.RedisURL)
	f.must(err)
	f.rdb = redis.NewClient(opt)
	t.Cleanup(func() { f.rdb.Close() })
	f.must(f.rdb.FlushDB(ctx).Err())
	return f
}

func (f *fixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *fixture) count(query string, args ...any) (n int) {
	f.Helper()
	f.must(f.db.QueryRow(f.ctx, query, args...).Scan(&n))
	return n
}

func (f *fixture) eventually(what string, ok func() bool) {
	f.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	f.Fatalf("timed out waiting for: %s", what)
}

func comment(id, user, text string) event.Event {
	return event.Event{ID: id, Type: event.Comment, RoomID: "room", UserID: user, Text: text, ReceivedAt: time.Now()}
}

func decision(id, user, category string, action policy.Action, points int) store.Decision {
	r := policy.Rule{ID: fmt.Sprintf("%s-%d", category, points), Category: category, Action: action, Points: points, SLA: time.Hour}
	return store.Decision{
		Event: comment(id, user, "text"), Signals: []detect.Signal{{Name: "keyword", Category: category, Value: 1}},
		LiveVersion: "v1", ShadowVersion: "v2",
		Live: policy.Outcome{Action: action, Rule: r}, Shadow: policy.Outcome{Action: policy.Allow},
	}
}
