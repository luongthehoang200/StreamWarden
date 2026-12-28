// Package api is the HTTP interface.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/luongthehoang200/streamwarden/internal/event"
	"github.com/luongthehoang200/streamwarden/internal/metrics"
	"github.com/luongthehoang200/streamwarden/internal/perm"
	"github.com/luongthehoang200/streamwarden/internal/queue"
	"github.com/luongthehoang200/streamwarden/internal/store"
)

const (
	maxBody  = 2 << 20
	maxBatch = 500
)

type Server struct {
	Store      *store.Store
	Queue      *queue.Queue
	Perms      *perm.Service
	Tokens     Tokens
	Gate       *Gate
	LeaseTime  time.Duration
	RedisReady func(context.Context) error
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, h http.HandlerFunc, roles ...Role) {
		mux.Handle(pattern, timed(pattern, s.Tokens.require(h, roles...)))
	}
	handle("POST /v1/events", s.ingest, Service)
	handle("GET /v1/users/{id}/permissions", s.permissions, Service, Moderator)
	handle("GET /v1/users/{id}/strikes", s.strikes, Service, Moderator)
	handle("POST /v1/strikes/{id}/appeals", s.openAppeal, Service)

	handle("POST /v1/cases/claim", s.claim, Moderator)
	handle("POST /v1/cases/{id}/resolve", s.resolve, Moderator)
	handle("GET /v1/appeals", s.appeals, Moderator)
	handle("POST /v1/appeals/{id}/decide", s.decide, Moderator)
	handle("GET /v1/stats/rules", s.ruleStats, Moderator, Admin)
	handle("GET /v1/stats/shadow", s.shadowStats, Moderator, Admin)

	handle("GET /v1/dead-letters", s.deadCount, Admin)
	handle("POST /v1/dead-letters/retry", s.retryDead, Admin)

	mux.Handle("GET /metrics", promhttp.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", s.ready)
	return mux
}

func (s *Server) ingest(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Events []event.Event `json:"events"`
	}
	if !decode(w, r, &in) {
		return
	}
	if len(in.Events) == 0 || len(in.Events) > maxBatch {
		fail(w, http.StatusBadRequest, fmt.Sprintf("events must hold 1-%d items", maxBatch))
		return
	}
	now := time.Now().UTC()
	for i := range in.Events {
		// Clean user-written text instead of failing the producer's whole batch.
		in.Events[i].Text = strings.ReplaceAll(in.Events[i].Text, "\x00", "")
		if err := in.Events[i].Validate(); err != nil {
			fail(w, http.StatusBadRequest, fmt.Sprintf("events[%d]: %v", i, err))
			return
		}
		in.Events[i].ReceivedAt = now
	}
	count := func(result string) { metrics.Ingested.WithLabelValues(result).Add(float64(len(in.Events))) }

	// Refusing early beats accepting work that would only be judged long after the
	// stream has ended. Producers retry with the same ids, which is safe.
	if !s.Gate.Open() {
		count("shed")
		w.Header().Set("Retry-After", "1")
		fail(w, http.StatusServiceUnavailable, "moderation backlog is full, retry later")
		return
	}
	if err := s.Queue.Publish(r.Context(), in.Events); err != nil {
		count("error")
		internal(w, r, err)
		return
	}
	count("accepted")
	reply(w, http.StatusAccepted, map[string]int{"accepted": len(in.Events)})
}

func (s *Server) permissions(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !storable(w, id) {
		return
	}
	p, err := s.Perms.Get(r.Context(), id)
	result(w, r, p, err)
}

func (s *Server) strikes(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !storable(w, id) {
		return
	}
	k, err := s.Store.Strikes(r.Context(), id)
	result(w, r, map[string]any{"strikes": orEmpty(k)}, err)
}

func (s *Server) openAppeal(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var in struct {
		UserID string `json:"user_id"`
		Reason string `json:"reason"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	if in.UserID == "" || in.Reason == "" || len(in.Reason) > 2000 {
		fail(w, http.StatusBadRequest, "user_id and a reason of at most 2000 bytes are required")
		return
	}
	if !storable(w, in.UserID, in.Reason) {
		return
	}
	appeal, err := s.Store.OpenAppeal(r.Context(), id, in.UserID, in.Reason)
	result(w, r, map[string]int64{"appeal_id": appeal}, err)
}

func (s *Server) claim(w http.ResponseWriter, r *http.Request) {
	c, err := s.Store.ClaimCase(r.Context(), caller(r).Name, s.LeaseTime)
	if errors.Is(err, store.ErrNotFound) {
		w.WriteHeader(http.StatusNoContent) // the queue is empty
		return
	}
	result(w, r, c, err)
}

func (s *Server) resolve(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var in struct {
		LeaseToken string `json:"lease_token"`
		Verdict    string `json:"verdict"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	if in.Verdict != "violation" && in.Verdict != "clear" {
		fail(w, http.StatusBadRequest, "verdict must be violation or clear")
		return
	}
	if !storable(w, in.LeaseToken) {
		return
	}
	user, changed, err := s.Store.ResolveCase(r.Context(), id, in.LeaseToken, caller(r).Name, in.Verdict)
	s.refresh(r.Context(), user, changed && err == nil)
	result(w, r, map[string]any{"case_id": id, "strike_issued": changed}, err)
}

func (s *Server) appeals(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.Appeals(r.Context())
	result(w, r, map[string]any{"appeals": orEmpty(a)}, err)
}

func (s *Server) decide(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	var in struct {
		Verdict string `json:"verdict"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	if in.Verdict != "upheld" && in.Verdict != "overturned" {
		fail(w, http.StatusBadRequest, "verdict must be upheld or overturned")
		return
	}
	user, changed, err := s.Store.DecideAppeal(r.Context(), id, caller(r).Name, in.Verdict)
	s.refresh(r.Context(), user, changed && err == nil)
	result(w, r, map[string]any{"appeal_id": id, "verdict": in.Verdict}, err)
}

func (s *Server) ruleStats(w http.ResponseWriter, r *http.Request) {
	since, ok := since(w, r)
	if !ok {
		return
	}
	st, err := s.Store.RuleStats(r.Context(), since)
	result(w, r, map[string]any{"rules": orEmpty(st)}, err)
}

func (s *Server) shadowStats(w http.ResponseWriter, r *http.Request) {
	since, ok := since(w, r)
	if !ok {
		return
	}
	st, err := s.Store.ShadowStats(r.Context(), since)
	result(w, r, map[string]any{"verdicts": orEmpty(st)}, err)
}

func (s *Server) deadCount(w http.ResponseWriter, r *http.Request) {
	n, err := s.Queue.DeadCount(r.Context())
	result(w, r, map[string]int64{"count": n}, err)
}

func (s *Server) retryDead(w http.ResponseWriter, r *http.Request) {
	n, err := s.Queue.RetryDead(r.Context(), 1000)
	result(w, r, map[string]int{"retried": n}, err)
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := errors.Join(s.Store.Ping(ctx), s.RedisReady(ctx)); err != nil {
		slog.Warn("not ready", "err", err)
		fail(w, http.StatusServiceUnavailable, "a dependency is unavailable")
		return
	}
	w.WriteHeader(http.StatusOK)
}

// refresh makes a change visible at once. The outbox does it again reliably, so a
// failure here only costs a moment.
func (s *Server) refresh(ctx context.Context, userID string, changed bool) {
	if !changed {
		return
	}
	if err := s.Perms.Refresh(ctx, userID); err != nil {
		slog.Warn("permission refresh failed", "err", err)
	}
}

// --- helpers ---

func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			fail(w, http.StatusRequestEntityTooLarge, "body too large")
		} else {
			fail(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		}
		return false
	}
	return true
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		fail(w, http.StatusBadRequest, "id must be a number")
	}
	return id, err == nil
}

// storable refuses text that Postgres would reject with an error.
func storable(w http.ResponseWriter, values ...string) bool {
	for _, v := range values {
		if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			fail(w, http.StatusBadRequest, "text must be valid UTF-8 without NUL characters")
			return false
		}
	}
	return true
}

// since reads ?hours=N, defaulting to the last day.
func since(w http.ResponseWriter, r *http.Request) (time.Time, bool) {
	hours := 24
	if v := r.URL.Query().Get("hours"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 24*90 {
			fail(w, http.StatusBadRequest, "hours must be between 1 and 2160")
			return time.Time{}, false
		}
		hours = n
	}
	return time.Now().Add(-time.Duration(hours) * time.Hour), true
}

func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func result(w http.ResponseWriter, r *http.Request, v any, err error) {
	switch {
	case err == nil:
		reply(w, http.StatusOK, v)
	case errors.Is(err, store.ErrNotFound):
		fail(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrConflict):
		fail(w, http.StatusConflict, "already handled, or no longer yours")
	case errors.Is(err, store.ErrForbidden):
		fail(w, http.StatusForbidden, "you issued this strike, so someone else must judge the appeal")
	default:
		internal(w, r, err)
	}
}

func internal(w http.ResponseWriter, r *http.Request, err error) {
	slog.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	fail(w, http.StatusInternalServerError, "internal error")
}

func fail(w http.ResponseWriter, status int, msg string) {
	reply(w, status, map[string]string{"error": msg})
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Debug("response write failed", "err", err)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func timed(route string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, rec := time.Now(), &statusRecorder{w, http.StatusOK}
		next.ServeHTTP(rec, r)
		metrics.HTTPSeconds.WithLabelValues(route, strconv.Itoa(rec.status)).Observe(time.Since(start).Seconds())
	})
}
