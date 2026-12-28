// Package detect turns events into signals. It measures; it never decides. The
// thresholds live in package policy, which lets one set of signals be judged by
// the live policy and a shadow policy at the same time.
package detect

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/luongthehoang200/streamwarden/internal/event"
)

// Signal is one measurement, e.g. {flood, spam, 14} = 14 comments in the window.
type Signal struct {
	Name     string  `json:"name"`
	Category string  `json:"category"`
	Value    float64 `json:"value"`
}

const (
	Keyword     = "keyword"     // blocklist hits in the text
	Flood       = "flood"       // comments by this user in this room, last 10s
	Coordinated = "coordinated" // distinct users posting this same text in this room, last 60s
	Reports     = "reports"     // distinct viewers reporting this stream, last 5m
	Model       = "model"       // score from an upstream model

	floodWindow       = 10 * time.Second
	coordinatedWindow = time.Minute
	reportsWindow     = 5 * time.Minute

	// Below this length, identical comments ("lol", "first") are normal.
	minCoordinatedLen = 20
)

type Detector struct {
	matcher *Matcher
	rdb     redis.UniversalClient
}

func New(m *Matcher, rdb redis.UniversalClient) *Detector { return &Detector{m, rdb} }

func (d *Detector) Detect(ctx context.Context, e event.Event) ([]Signal, error) {
	switch e.Type {
	case event.Comment:
		return d.comment(ctx, e)
	case event.ViewerReport:
		// Members are reporters, so one angry viewer counts once however often they report.
		pipe := d.rdb.TxPipeline()
		n := window(ctx, pipe, key("reports", e.RoomID, e.UserID), e.ReporterID, e.ReceivedAt, reportsWindow)
		if _, err := pipe.Exec(ctx); err != nil {
			return nil, fmt.Errorf("reports window: %w", err)
		}
		return []Signal{{Reports, "reported", float64(n.Val())}}, nil
	case event.ModelScore:
		return []Signal{{Model, e.Label, e.Score}}, nil
	}
	return nil, fmt.Errorf("unknown event type %q", e.Type)
}

func (d *Detector) comment(ctx context.Context, e event.Event) ([]Signal, error) {
	words := splitWords(e.Text)
	text := strings.Join(joinSpelledOut(words), " ")

	pipe := d.rdb.TxPipeline()
	flood := window(ctx, pipe, key("flood", e.RoomID, e.UserID), e.ID, e.ReceivedAt, floodWindow)
	var same *redis.IntCmd
	if len(text) >= minCoordinatedLen {
		h := fnv.New64a()
		h.Write([]byte(text))
		same = window(ctx, pipe, key("same", e.RoomID, strconv.FormatUint(h.Sum64(), 36)), e.UserID, e.ReceivedAt, coordinatedWindow)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, fmt.Errorf("comment windows: %w", err)
	}

	signals := []Signal{{Flood, "spam", float64(flood.Val())}}
	if same != nil {
		signals = append(signals, Signal{Coordinated, "spam", float64(same.Val())})
	}
	for category, n := range d.matcher.match(words) {
		signals = append(signals, Signal{Keyword, category, float64(n)})
	}
	slices.SortFunc(signals, func(a, b Signal) int {
		return strings.Compare(a.Name+"/"+a.Category, b.Name+"/"+b.Category)
	})
	return signals, nil
}

// window adds member to a sliding window and returns a command holding the
// window's size. Re-adding the same member changes nothing, which is what makes
// detection safe under at-least-once delivery. A plain INCR would double count.
func window(ctx context.Context, p redis.Pipeliner, key, member string, at time.Time, size time.Duration) *redis.IntCmd {
	now, oldest := at.UnixMilli(), at.Add(-size).UnixMilli()
	p.ZAdd(ctx, key, redis.Z{Score: float64(now), Member: member})
	p.ZRemRangeByScore(ctx, key, "-inf", strconv.FormatInt(oldest, 10))
	p.PExpire(ctx, key, size)
	return p.ZCard(ctx, key)
}

// key length-prefixes each part so ids containing ":" cannot collide.
func key(kind string, parts ...string) string {
	var b strings.Builder
	b.WriteString("win:" + kind)
	for _, p := range parts {
		fmt.Fprintf(&b, ":%d:%s", len(p), p)
	}
	return b.String()
}
