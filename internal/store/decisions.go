package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/luongthehoang200/streamwarden/internal/detect"
	"github.com/luongthehoang200/streamwarden/internal/event"
	"github.com/luongthehoang200/streamwarden/internal/policy"
)

type Decision struct {
	Event                      event.Event
	Signals                    []detect.Signal
	Live, Shadow               policy.Outcome
	LiveVersion, ShadowVersion string
}

// Apply records a decision and its effect (a strike or a review case) in one
// transaction. Applying the same event again does nothing, so the queue may
// deliver it any number of times. It reports whether the account's permissions
// may have changed.
func (s *Store) Apply(ctx context.Context, d Decision) (changed bool, err error) {
	e := d.Event
	err = s.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO decisions (event_id, room_id, user_id, live_version, live_action, live_rule,
			                       shadow_version, shadow_action, shadow_rule, signals, received_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
			ON CONFLICT (event_id) DO NOTHING`,
			e.ID, e.RoomID, e.UserID, d.LiveVersion, d.Live.Action, d.Live.Rule.ID,
			d.ShadowVersion, d.Shadow.Action, d.Shadow.Rule.ID, d.Signals, e.ReceivedAt)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		switch d.Live.Action {
		case policy.Enforce:
			changed, err = s.strike(ctx, tx, newStrike{
				userID: e.UserID, category: d.Live.Rule.Category, ruleID: d.Live.Rule.ID,
				points: d.Live.Rule.Points, eventID: &e.ID, issuedBy: "machine",
			})
			return err
		case policy.Review:
			return openCase(ctx, tx, d)
		}
		return nil
	})
	return changed, err
}

// openCase adds a case to the review queue, or folds the event into the account's
// open case for the same room and category. A claimed case is left alone: its
// moderator has already read the evidence, and their verdict must not cover
// something they never saw.
func openCase(ctx context.Context, tx pgx.Tx, d Decision) error {
	const maxEvidence = 5
	e, r := d.Event, d.Live.Rule
	evidence := []map[string]any{{"event_id": e.ID, "type": e.Type, "text": e.Text, "signals": d.Signals}}
	// If a worse rule joins the case, the case takes on that rule and its
	// points, so a reviewer who confirms it issues the right size of strike.
	_, err := tx.Exec(ctx, `
		INSERT INTO cases (user_id, room_id, category, rule_id, points, evidence, due_at)
		VALUES ($1, $2, $3, $4, $5, $6, clock_timestamp() + make_interval(secs => $7))
		ON CONFLICT (user_id, room_id, category) WHERE status = 'open' DO UPDATE SET
			hits     = cases.hits + 1,
			due_at   = LEAST(cases.due_at, EXCLUDED.due_at),
			rule_id  = CASE WHEN EXCLUDED.points > cases.points THEN EXCLUDED.rule_id ELSE cases.rule_id END,
			points   = GREATEST(cases.points, EXCLUDED.points),
			evidence = CASE WHEN jsonb_array_length(cases.evidence) < $8
			                THEN cases.evidence || EXCLUDED.evidence ELSE cases.evidence END`,
		e.UserID, e.RoomID, r.Category, r.ID, r.Points, evidence, r.SLA.Seconds(), maxEvidence)
	return err
}

// RuleStats says how often humans agreed with a rule. This is how a policy owner
// sees which thresholds need work.
type RuleStats struct {
	RuleID     string `json:"rule_id"`
	Confirmed  int    `json:"cases_confirmed"`    // reviewer agreed
	Cleared    int    `json:"cases_cleared"`      // reviewer disagreed: false positive
	Auto       int    `json:"auto_strikes"`       // enforced with no human involved
	Overturned int    `json:"strikes_overturned"` // reversed on appeal
}

func (s *Store) RuleStats(ctx context.Context, since time.Time) ([]RuleStats, error) {
	rows, err := s.db.Query(ctx, `
		SELECT rule_id, sum(confirmed)::int, sum(cleared)::int, sum(auto)::int, sum(overturned)::int
		FROM (
			SELECT rule_id, (verdict = 'violation')::int AS confirmed, (verdict = 'clear')::int AS cleared,
			       0 AS auto, 0 AS overturned
			FROM cases WHERE resolved_at >= $1
			UNION ALL
			SELECT rule_id, 0, 0, (event_id IS NOT NULL)::int, (revoked_at IS NOT NULL)::int
			FROM strikes WHERE created_at >= $1
		) t GROUP BY rule_id ORDER BY rule_id`, since)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[RuleStats])
}

// ShadowCell counts events on which the two policies gave this pair of verdicts.
// Events both policies allowed are not stored, so that pair never appears.
type ShadowCell struct {
	LiveVersion   string `json:"live_version"`
	ShadowVersion string `json:"shadow_version"`
	Live          string `json:"live"`
	Shadow        string `json:"shadow"`
	Events        int    `json:"events"`
}

func (s *Store) ShadowStats(ctx context.Context, since time.Time) ([]ShadowCell, error) {
	rows, err := s.db.Query(ctx, `
		SELECT live_version, shadow_version, live_action, shadow_action, count(*)::int
		FROM decisions WHERE decided_at >= $1
		GROUP BY 1, 2, 3, 4 ORDER BY 1, 2, 3, 4`, since)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ShadowCell])
}
