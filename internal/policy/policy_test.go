package policy

import (
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/luongthehoang200/streamwarden/internal/detect"
)

func TestShippedPoliciesLoad(t *testing.T) {
	for _, f := range []string{"live.yaml", "shadow.yaml"} {
		if _, err := Load(filepath.Join("../../policies", f)); err != nil {
			t.Error(err)
		}
	}
}

func TestLoadRejectsMistakes(t *testing.T) {
	const strikes = "\nstrikes: {ttl: 1h, ladder: [{points: 1, name: w}]}"
	for name, doc := range map[string]string{
		"misspelled field": `{version: a, rules: [{id: r, signal: flood, category: spam, mn: 3, action: review, points: 1, sla: 1m}]}`,
		"unknown signal":   "version: a\nrules: [{id: r, signal: flod, category: spam, min: 3, action: enforce, points: 1}]" + strikes,
		"review, no sla":   "version: a\nrules: [{id: r, signal: flood, category: spam, min: 3, action: review, points: 1}]" + strikes,
		"ladder unordered": "version: a\nstrikes: {ttl: 1h, ladder: [{points: 3, name: a}, {points: 2, name: b}]}",
	} {
		path := filepath.Join(t.TempDir(), "p.yaml")
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestEvaluatePicksMostSevere(t *testing.T) {
	p := &Policy{Rules: []Rule{
		{ID: "big-review", Signal: "keyword", Category: "a", Min: 1, Action: Review, Points: 9},
		{ID: "small-enforce", Signal: "keyword", Category: "b", Min: 1, Action: Enforce, Points: 1},
		{ID: "big-enforce", Signal: "flood", Category: "spam", Min: 10, Action: Enforce, Points: 2},
	}}
	a, b := detect.Signal{Name: "keyword", Category: "a", Value: 1}, detect.Signal{Name: "keyword", Category: "b", Value: 1}
	flood := func(n float64) detect.Signal { return detect.Signal{Name: "flood", Category: "spam", Value: n} }
	for _, tc := range []struct {
		signals []detect.Signal
		want    string
	}{
		{nil, ""},
		{[]detect.Signal{flood(9)}, ""},
		{[]detect.Signal{a}, "big-review"},
		{[]detect.Signal{a, b}, "small-enforce"},
		{[]detect.Signal{a, b, flood(10)}, "big-enforce"},
	} {
		if got := p.Evaluate(tc.signals).Rule.ID; got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.signals, got, tc.want)
		}
	}
}

var ladder = Strikes{TTL: 90 * 24 * time.Hour, Ladder: []Step{
	{Points: 1, Name: "warning"},
	{Points: 3, Name: "mute", Blocks: []string{Comment}, Duration: 24 * time.Hour},
	{Points: 6, Name: "suspend", Blocks: []string{Comment, GoLive}, Duration: 168 * time.Hour},
	{Points: 10, Name: "ban", Blocks: []string{Comment, GoLive}},
}}

func TestReplayEscalatesAndExpires(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(days, points int) Strike {
		c := t0.AddDate(0, 0, days)
		return Strike{Points: points, CreatedAt: c, ExpiresAt: c.Add(ladder.TTL)}
	}
	// The first strike has expired by day 91, so 2+2 points count there, not 4+2.
	h := []Strike{at(0, 2), at(10, 2), at(91, 2), at(92, 6)}
	want := []string{"warning", "mute", "mute", "ban"}
	for i, p := range ladder.Replay(h) {
		if p.Name != want[i] {
			t.Errorf("strike %d: %s, want %s", i, p.Name, want[i])
		}
	}
	h[1].Revoked = true
	want = []string{"warning", "", "warning", "suspend"}
	for i, p := range ladder.Replay(h) {
		if p.Name != want[i] {
			t.Errorf("after revoking, strike %d: %q, want %q", i, p.Name, want[i])
		}
	}
}

// Whatever the history, revoking a strike never makes any penalty harsher.
func TestRevokingNeverMakesThingsWorse(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for range 5000 {
		at, h := time.Unix(0, 0), []Strike{}
		for range 1 + r.IntN(10) {
			at = at.Add(time.Duration(r.IntN(40*24)) * time.Hour)
			h = append(h, Strike{Points: 1 + r.IntN(6), CreatedAt: at, ExpiresAt: at.Add(ladder.TTL), Revoked: r.IntN(4) == 0})
		}
		before := ladder.Replay(h)
		h[r.IntN(len(h))].Revoked = true
		for i, after := range ladder.Replay(h) {
			if after.Level > before[i].Level {
				t.Fatalf("strike %d went from level %d to %d: %+v", i, before[i].Level, after.Level, h)
			}
		}
	}
}
