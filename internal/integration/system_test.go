package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/luongthehoang200/streamwarden/internal/api"
	"github.com/luongthehoang200/streamwarden/internal/detect"
	"github.com/luongthehoang200/streamwarden/internal/event"
	"github.com/luongthehoang200/streamwarden/internal/perm"
	"github.com/luongthehoang200/streamwarden/internal/policy"
	"github.com/luongthehoang200/streamwarden/internal/queue"
	"github.com/luongthehoang200/streamwarden/internal/store"
	"github.com/luongthehoang200/streamwarden/internal/worker"
)

type system struct {
	*fixture
	queue  *queue.Queue
	perms  *perm.Service
	policy *policy.Policy
	det    *detect.Detector
}

func newSystem(t *testing.T) *system {
	t.Helper()
	p, err := policy.Load("../../policies/live.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f := setup(t, p.Strikes)
	q, err := queue.Open(f.ctx, f.rdb)
	f.must(err)
	return &system{f, q, perm.New(f.rdb, f.store), p, detect.New(detect.NewMatcher(p.Terms), f.rdb)}
}

// work runs a worker until the returned function is called or the test ends.
func (s *system) work(name string, d worker.Detector) (stop func()) {
	ctx, cancel := context.WithCancel(s.ctx)
	w := worker.New(worker.Config{
		Consumer: name, Concurrency: 8, RetryAfter: 50 * time.Millisecond, MaxAttempts: 3, DrainTimeout: time.Second,
	}, s.queue, d, s.policy, s.policy, s.store, func(ctx context.Context, u string) { _ = s.perms.Refresh(ctx, u) })
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	s.Cleanup(stop)
	return stop
}

func (s *system) drained() bool {
	n, err := s.queue.Backlog(s.ctx)
	return err == nil && n == 0
}

type detectorFunc func(context.Context, event.Event) ([]detect.Signal, error)

func (f detectorFunc) Detect(ctx context.Context, e event.Event) ([]detect.Signal, error) {
	return f(ctx, e)
}

func TestWindowsIgnoreRedelivery(t *testing.T) {
	s := newSystem(t)
	e := comment("same-id", "u", "hello")
	for range 30 {
		signals, err := s.det.Detect(s.ctx, e)
		s.must(err)
		if signals[0].Name != detect.Flood || signals[0].Value != 1 {
			t.Fatalf("got %+v, want a flood count of 1 however often it is delivered", signals)
		}
	}
	// One viewer reporting 30 times is still one reporter.
	var last []detect.Signal
	for i := range 30 {
		var err error
		last, err = s.det.Detect(s.ctx, event.Event{ID: fmt.Sprint(i), Type: event.ViewerReport, RoomID: "r", UserID: "u", ReporterID: "angry", ReceivedAt: time.Now()})
		s.must(err)
	}
	if last[0].Value != 1 {
		t.Errorf("reports = %v, want 1", last[0].Value)
	}
}

// Workers crash at the worst moment, after committing and before acknowledging,
// and the producer sends everything twice. Nothing may be lost or double counted.
func TestCrashesAndDuplicatesChangeNothing(t *testing.T) {
	s := newSystem(t)
	const users = 100
	var events []event.Event
	for i := range users {
		events = append(events, comment(fmt.Sprint("e", i), fmt.Sprint("u", i), "fr33 c0ins here"))
	}
	s.must(s.queue.Publish(s.ctx, events))
	s.must(s.queue.Publish(s.ctx, events))

	// A worker that took 60 messages, fully applied half of them, then died.
	taken, err := s.queue.Read(s.ctx, "doomed", 60, time.Second)
	s.must(err)
	for _, d := range taken[:30] {
		var e event.Event
		s.must(json.Unmarshal([]byte(d.Body), &e))
		signals, err := s.det.Detect(s.ctx, e)
		s.must(err)
		o := s.policy.Evaluate(signals)
		_, err = s.store.Apply(s.ctx, store.Decision{Event: e, Signals: signals, Live: o, Shadow: o, LiveVersion: "v", ShadowVersion: "v"})
		s.must(err)
	}

	s.work("w1", s.det)
	s.work("w2", s.det)
	s.eventually("queue to drain", s.drained)
	if n := s.count(`SELECT count(*) FROM strikes`); n != users {
		t.Errorf("%d strikes, want %d", n, users)
	}
	if n := s.count(`SELECT count(DISTINCT user_id) FROM strikes`); n != users {
		t.Errorf("%d users struck, want %d", n, users)
	}
}

func TestFailuresRetryThenDeadLetter(t *testing.T) {
	s := newSystem(t)
	var mu sync.Mutex
	attempts := map[string]int{}
	broken := true
	d := detectorFunc(func(ctx context.Context, e event.Event) ([]detect.Signal, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts[e.ID]++
		if e.ID == "flaky" && attempts[e.ID] < 3 {
			return nil, errors.New("redis hiccup")
		}
		if e.ID == "cursed" && broken {
			panic("bug")
		}
		return nil, nil
	})
	s.must(s.queue.Publish(s.ctx, []event.Event{comment("flaky", "u", "x"), comment("cursed", "u", "x"), comment("fine", "u", "x")}))
	stop := s.work("w", d)
	s.eventually("queue to drain", s.drained)
	stop()
	if attempts["flaky"] != 3 || attempts["cursed"] != 3 || attempts["fine"] != 1 {
		t.Errorf("attempts = %v", attempts)
	}
	if n, err := s.queue.DeadCount(s.ctx); err != nil || n != 1 {
		t.Fatalf("dead letters = %d, %v; want 1", n, err)
	}

	// After the fix ships, the dead letter can be replayed.
	broken = false
	n, err := s.queue.RetryDead(s.ctx, 10)
	s.must(err)
	s.work("w", d)
	s.eventually("retried message to succeed", s.drained)
	if left, _ := s.queue.DeadCount(s.ctx); n != 1 || left != 0 {
		t.Errorf("retried %d, %d still dead", n, left)
	}
}

func TestPermissionsWorkWithoutRedis(t *testing.T) {
	s := newSystem(t)
	_, err := s.store.Apply(s.ctx, decision("e", "u", "scam", policy.Enforce, 10))
	s.must(err)
	dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 50 * time.Millisecond})
	defer dead.Close()
	p, err := perm.New(dead, s.store).Get(s.ctx, "u")
	s.must(err)
	if p.CanGoLive || p.CanComment {
		t.Errorf("got %+v, want banned", p)
	}
}

func TestPenaltyEndsOnTime(t *testing.T) {
	s := newSystem(t)
	_, err := s.store.Apply(s.ctx, decision("e", "u", "scam", policy.Enforce, 3))
	s.must(err)
	_, err = s.db.Exec(s.ctx, `UPDATE strikes SET penalty_ends_at = clock_timestamp() + interval '500 ms'`)
	s.must(err)
	p, err := s.perms.Get(s.ctx, "u") // now cached
	s.must(err)
	if p.CanComment {
		t.Fatal("should be muted")
	}
	s.eventually("mute to end", func() bool {
		p, err := s.perms.Get(s.ctx, "u")
		return err == nil && p.CanComment
	})
}

func TestHTTPEndToEnd(t *testing.T) {
	s := newSystem(t)
	tokens, err := api.ParseTokens("live:service:service-token,alice:moderator:alice-token,bob:moderator:bob-token,ops:admin:admin-token")
	s.must(err)
	gate := api.NewGate(s.queue, 5)
	srv := httptest.NewServer((&api.Server{
		Store: s.store, Queue: s.queue, Perms: s.perms, Tokens: tokens, Gate: gate, LeaseTime: time.Minute,
		RedisReady: func(ctx context.Context) error { return s.rdb.Ping(ctx).Err() },
	}).Handler())
	defer srv.Close()

	call := func(token, method, path, body string, want int) map[string]any {
		t.Helper()
		req, err := http.NewRequestWithContext(s.ctx, method, srv.URL+path, bytes.NewBufferString(body))
		s.must(err)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		s.must(err)
		defer res.Body.Close()
		out := map[string]any{}
		if res.StatusCode != http.StatusNoContent {
			s.must(json.NewDecoder(res.Body).Decode(&out))
		}
		if res.StatusCode != want {
			t.Fatalf("%s %s: status %d %v, want %d", method, path, res.StatusCode, out, want)
		}
		return out
	}

	call("wrong", "GET", "/v1/appeals", "", 401)
	call("service-token", "POST", "/v1/cases/claim", "", 403)
	call("service-token", "POST", "/v1/events", `{"events":[]}`, 400)
	call("service-token", "POST", "/v1/events", `{"events":[{"id":"x","type":"nope","room_id":"r","user_id":"u"}]}`, 400)
	call("service-token", "POST", "/v1/events", `{"evnts":[]}`, 400)
	call("alice-token", "POST", "/v1/cases/claim", "", 204)

	// Text Postgres cannot store is the caller's mistake, not a server error.
	call("service-token", "GET", "/v1/users/a%00b/permissions", "", 400)
	call("service-token", "GET", "/v1/users/%ff/strikes", "", 400)
	call("service-token", "POST", "/v1/strikes/1/appeals", `{"user_id":"u","reason":"a\u0000b"}`, 400)
	call("service-token", "POST", "/v1/strikes/1/appeals", `{"user_id":"u\u0000","reason":"x"}`, 400)
	call("alice-token", "POST", "/v1/cases/1/resolve", `{"lease_token":"\u0000","verdict":"clear"}`, 400)

	// A NUL byte must not shield a comment from moderation.
	call("service-token", "POST", "/v1/events", `{"events":[
		{"id":"1","type":"comment","room_id":"r","user_id":"troll","text":"i know where you\u0000 live"},
		{"id":"2","type":"model_score","room_id":"r","user_id":"nude","label":"nudity","score":0.99}]}`, 202)
	s.work("w", s.det)
	s.eventually("events to be processed", s.drained)

	if p := call("service-token", "GET", "/v1/users/nude/permissions", "", 200); p["can_go_live"] != false {
		t.Errorf("nude: %v", p)
	}
	if p := call("service-token", "GET", "/v1/users/troll/permissions", "", 200); p["can_comment"] != true {
		t.Errorf("nobody has reviewed the troll yet: %v", p)
	}
	c := call("alice-token", "POST", "/v1/cases/claim", "", 200)
	verdict := fmt.Sprintf(`{"lease_token":%q,"verdict":"violation"}`, c["lease_token"])
	path := fmt.Sprintf("/v1/cases/%v/resolve", c["id"])
	call("bob-token", "POST", path, verdict, 409) // the lease belongs to alice
	call("alice-token", "POST", path, verdict, 200)
	call("alice-token", "POST", path, verdict, 409)
	if p := call("service-token", "GET", "/v1/users/troll/permissions", "", 200); p["can_comment"] != false {
		t.Errorf("troll should be muted at once: %v", p)
	}

	k := call("service-token", "GET", "/v1/users/troll/strikes", "", 200)["strikes"].([]any)[0].(map[string]any)
	a := call("service-token", "POST", fmt.Sprintf("/v1/strikes/%v/appeals", k["id"]), `{"user_id":"troll","reason":"lyrics"}`, 200)
	decide := fmt.Sprintf("/v1/appeals/%v/decide", a["appeal_id"])
	call("alice-token", "POST", decide, `{"verdict":"upheld"}`, 403)
	call("bob-token", "POST", decide, `{"verdict":"overturned"}`, 200)
	if p := call("service-token", "GET", "/v1/users/troll/permissions", "", 200); p["can_comment"] != true {
		t.Errorf("appeal should restore the troll at once: %v", p)
	}
	if st := call("alice-token", "GET", "/v1/stats/rules", "", 200)["rules"].([]any); len(st) != 2 {
		t.Errorf("rule stats: %v", st)
	}
}

func TestIngestShedsLoadWhenBacklogged(t *testing.T) {
	s := newSystem(t)
	gate := api.NewGate(s.queue, 3)
	var events []event.Event
	for i := range 3 {
		events = append(events, comment(fmt.Sprint(i), "u", "hi"))
	}
	gate.Sample(s.ctx)
	if !gate.Open() {
		t.Fatal("closed on an empty queue")
	}
	s.must(s.queue.Publish(s.ctx, events))
	gate.Sample(s.ctx)
	if gate.Open() {
		t.Fatal("open with a full backlog")
	}
	stop := s.work("w", s.det)
	s.eventually("queue to drain", s.drained)
	stop()
	gate.Sample(s.ctx)
	if !gate.Open() {
		t.Fatal("still closed after draining")
	}
}
