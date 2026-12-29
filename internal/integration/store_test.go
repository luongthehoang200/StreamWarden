package integration

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/luongthehoang200/streamwarden/internal/policy"
	"github.com/luongthehoang200/streamwarden/internal/store"
)

func TestRedeliveredEventStrikesOnce(t *testing.T) {
	f := setup(t, strikes) // no cooldown, so only idempotency can prevent a second strike
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := f.store.Apply(f.ctx, decision("e1", "u", "scam", policy.Enforce, 2)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := f.count(`SELECT count(*) FROM strikes`); n != 1 {
		t.Fatalf("%d strikes, want 1", n)
	}
}

// Without the account lock, concurrent strikes miss each other and the account
// gets several first-offence penalties.
func TestConcurrentStrikesEscalateInOrder(t *testing.T) {
	f := setup(t, strikes)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			if _, err := f.store.Apply(f.ctx, decision(fmt.Sprint("e", i), "u", "scam", policy.Enforce, 1)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	h, err := f.store.Strikes(f.ctx, "u")
	f.must(err)
	want := []string{"warning", "warning", "mute", "mute", "mute", "suspend", "suspend", "suspend", "suspend", "ban", "ban", "ban"}
	if len(h) != len(want) {
		t.Fatalf("%d strikes, want %d", len(h), len(want))
	}
	for i, k := range h {
		if k.Penalty != want[i] {
			t.Errorf("strike %d: %s, want %s", i+1, k.Penalty, want[i])
		}
	}
}

func TestCooldownMakesABurstOneOffence(t *testing.T) {
	rules := strikes
	rules.Cooldown = time.Hour
	f := setup(t, rules)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if _, err := f.store.Apply(f.ctx, decision(fmt.Sprint("e", i), "u", "spam", policy.Enforce, 1)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	_, err := f.store.Apply(f.ctx, decision("other", "u", "scam", policy.Enforce, 1))
	f.must(err)
	if n := f.count(`SELECT count(*) FROM strikes`); n != 2 {
		t.Fatalf("%d strikes, want 1 for spam and 1 for scam", n)
	}
}

func TestCooldownDoesNotCancelAWorseConfirmedViolation(t *testing.T) {
	rules := strikes
	rules.Cooldown = time.Hour
	f := setup(t, rules)
	apply := func(id string, action policy.Action, points int) {
		t.Helper()
		_, err := f.store.Apply(f.ctx, decision(id, "u", "spam", action, points))
		f.must(err)
	}
	confirm := func(id string, points int) (struck bool) {
		t.Helper()
		apply(id, policy.Review, points)
		c, err := f.store.ClaimCase(f.ctx, "alice", time.Minute)
		f.must(err)
		_, struck, err = f.store.ResolveCase(f.ctx, c.ID, c.LeaseToken, "alice", "violation")
		f.must(err)
		return struck
	}
	apply("auto", policy.Enforce, 1)
	if confirm("equal", 1) {
		t.Error("an equal violation in the cooldown is the same offence, but was struck again")
	}
	if !confirm("worse", 6) {
		t.Error("a 6-point violation was cancelled by a 1-point strike")
	}
	if confirm("worse again", 6) {
		t.Error("the 6-point strike should absorb another of the same size")
	}
	apply("auto, bigger", policy.Enforce, 8)
	if n := f.count(`SELECT count(*) FROM strikes`); n != 2 {
		t.Errorf("%d strikes, want 2: automatic strikes stay subject to the cooldown", n)
	}
}

func TestRepeatSignalsShareACase(t *testing.T) {
	f := setup(t, strikes)
	for i := range 8 {
		_, err := f.store.Apply(f.ctx, decision(fmt.Sprint("e", i), "u", "threat", policy.Review, 2))
		f.must(err)
	}
	_, err := f.store.Apply(f.ctx, decision("worse", "u", "threat", policy.Review, 5))
	f.must(err)
	c, err := f.store.ClaimCase(f.ctx, "alice", time.Minute)
	f.must(err)
	if c.Hits != 9 || c.Points != 5 || c.RuleID != "threat-5" {
		t.Errorf("got hits=%d points=%d rule=%s, want 9, 5, threat-5", c.Hits, c.Points, c.RuleID)
	}
	if _, err := f.store.ClaimCase(f.ctx, "bob", time.Minute); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("second claim: %v, want nothing left", err)
	}
}

func TestEvidenceAfterClaimGetsItsOwnCase(t *testing.T) {
	f := setup(t, strikes)
	apply := func(id string, points int) {
		t.Helper()
		_, err := f.store.Apply(f.ctx, decision(id, "u", "threat", policy.Review, points))
		f.must(err)
	}
	apply("seen", 2)
	first, err := f.store.ClaimCase(f.ctx, "alice", time.Minute)
	f.must(err)
	apply("late", 5)
	apply("later", 5) // joins the new case
	_, _, err = f.store.ResolveCase(f.ctx, first.ID, first.LeaseToken, "alice", "clear")
	f.must(err)

	second, err := f.store.ClaimCase(f.ctx, "bob", time.Minute)
	f.must(err)
	if second.ID == first.ID || second.Hits != 2 || second.Points != 5 {
		t.Errorf("got case %d hits=%d points=%d, want a new case with 2 hits and 5 points", second.ID, second.Hits, second.Points)
	}
	if n := f.count(`SELECT hits FROM cases WHERE id = $1`, first.ID); n != 1 {
		t.Errorf("the cleared case has %d hits, want only the 1 alice saw", n)
	}
}

// Databases created before claimed cases were closed to new evidence.
func TestOldCaseIndexIsReplaced(t *testing.T) {
	f := setup(t, strikes)
	_, err := f.db.Exec(f.ctx, `DROP INDEX cases_open;
		CREATE UNIQUE INDEX cases_unresolved ON cases (user_id, room_id, category) WHERE status <> 'resolved'`)
	f.must(err)
	s, err := store.Open(f.ctx, env.DatabaseURL, strikes)
	f.must(err)
	s.Close()
	if n := f.count(`SELECT count(*) FROM pg_indexes WHERE indexname = 'cases_unresolved'`); n != 0 {
		t.Error("the old index is still there")
	}
	_, err = f.store.Apply(f.ctx, decision("e", "u", "threat", policy.Review, 1))
	f.must(err)
}

func TestModeratorsNeverShareACase(t *testing.T) {
	f := setup(t, strikes)
	const cases = 60
	for i := range cases {
		_, err := f.store.Apply(f.ctx, decision(fmt.Sprint("e", i), fmt.Sprint("u", i), "threat", policy.Review, 1))
		f.must(err)
	}
	var mu sync.Mutex
	seen := map[int64]bool{}
	var wg sync.WaitGroup
	for m := range 10 {
		wg.Go(func() {
			for {
				c, err := f.store.ClaimCase(f.ctx, fmt.Sprint("mod", m), time.Minute)
				if errors.Is(err, store.ErrNotFound) {
					return
				}
				if err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				if seen[c.ID] {
					t.Errorf("case %d handed out twice", c.ID)
				}
				seen[c.ID] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(seen) != cases {
		t.Errorf("%d cases handed out, want %d", len(seen), cases)
	}
}

func TestLateVerdictIsFencedOff(t *testing.T) {
	f := setup(t, strikes)
	_, err := f.store.Apply(f.ctx, decision("e", "u", "threat", policy.Review, 6))
	f.must(err)
	alice, err := f.store.ClaimCase(f.ctx, "alice", time.Millisecond)
	f.must(err)
	time.Sleep(20 * time.Millisecond)
	bob, err := f.store.ClaimCase(f.ctx, "bob", time.Minute)
	f.must(err)
	if alice.ID != bob.ID {
		t.Fatal("expired lease was not handed on")
	}
	if _, _, err := f.store.ResolveCase(f.ctx, alice.ID, alice.LeaseToken, "alice", "violation"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("alice's late verdict: %v, want conflict", err)
	}
	_, changed, err := f.store.ResolveCase(f.ctx, bob.ID, bob.LeaseToken, "bob", "clear")
	f.must(err)
	if changed || f.count(`SELECT count(*) FROM strikes`) != 0 {
		t.Error("cleared case produced a strike")
	}
}

func TestAppealLightensLaterPenalties(t *testing.T) {
	f := setup(t, strikes)
	for i, points := range []int{4, 1, 2} { // 4: mute, 5: mute, 7: suspend
		_, err := f.store.Apply(f.ctx, decision(fmt.Sprint("e", i), "u", "scam", policy.Enforce, points))
		f.must(err)
	}
	p, err := f.store.Permissions(f.ctx, "u")
	f.must(err)
	if p.CanComment || p.CanGoLive {
		t.Fatalf("expected a suspended account, got %+v", p)
	}
	h, err := f.store.Strikes(f.ctx, "u")
	f.must(err)

	if _, err := f.store.OpenAppeal(f.ctx, h[0].ID, "someone-else", "x"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("appeal by another user: %v", err)
	}
	id, err := f.store.OpenAppeal(f.ctx, h[0].ID, "u", "that was a joke")
	f.must(err)
	if _, err := f.store.OpenAppeal(f.ctx, h[0].ID, "u", "again"); !errors.Is(err, store.ErrConflict) {
		t.Errorf("second appeal: %v", err)
	}
	_, _, err = f.store.DecideAppeal(f.ctx, id, "bob", "overturned")
	f.must(err)
	if _, _, err := f.store.DecideAppeal(f.ctx, id, "bob", "upheld"); !errors.Is(err, store.ErrConflict) {
		t.Errorf("second decision: %v", err)
	}

	// Without the 4-point strike the others add up to 1 and 3 points.
	h, err = f.store.Strikes(f.ctx, "u")
	f.must(err)
	if h[1].Penalty != "warning" || h[2].Penalty != "mute" {
		t.Errorf("penalties after appeal: %s, %s; want warning, mute", h[1].Penalty, h[2].Penalty)
	}
	p, err = f.store.Permissions(f.ctx, "u")
	f.must(err)
	if p.CanComment || !p.CanGoLive || p.Version != 4 {
		t.Errorf("after appeal: %+v, want muted only, at version 4", p)
	}
}

func TestModeratorCannotJudgeOwnStrike(t *testing.T) {
	f := setup(t, strikes)
	_, err := f.store.Apply(f.ctx, decision("e", "u", "threat", policy.Review, 1))
	f.must(err)
	c, err := f.store.ClaimCase(f.ctx, "alice", time.Minute)
	f.must(err)
	_, _, err = f.store.ResolveCase(f.ctx, c.ID, c.LeaseToken, "alice", "violation")
	f.must(err)
	h, err := f.store.Strikes(f.ctx, "u")
	f.must(err)
	id, err := f.store.OpenAppeal(f.ctx, h[0].ID, "u", "unfair")
	f.must(err)
	if _, _, err := f.store.DecideAppeal(f.ctx, id, "alice", "upheld"); !errors.Is(err, store.ErrForbidden) {
		t.Errorf("alice judged a strike alice issued: %v", err)
	}
}

func TestOutboxSurvivesFailedPublish(t *testing.T) {
	f := setup(t, strikes)
	_, err := f.store.Apply(f.ctx, decision("e", "u", "scam", policy.Enforce, 1))
	f.must(err)
	down := errors.New("broker down")
	if _, err := f.store.DrainOutbox(f.ctx, 10, func([]store.Message) error { return down }); !errors.Is(err, down) {
		t.Fatalf("got %v", err)
	}
	var got []store.Message
	n, err := f.store.DrainOutbox(f.ctx, 10, func(m []store.Message) error { got = m; return nil })
	f.must(err)
	if n != 1 || got[0].Kind != "strike.issued" || got[0].UserID != "u" {
		t.Fatalf("after recovery: n=%d %+v", n, got)
	}
	if n := f.count(`SELECT count(*) FROM outbox`); n != 0 {
		t.Errorf("%d messages left", n)
	}
}
