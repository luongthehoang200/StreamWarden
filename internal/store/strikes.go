package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/luongthehoang200/streamwarden/internal/policy"
)

type Strike struct {
	ID        int64      `json:"id"`
	UserID    string     `json:"user_id"`
	Category  string     `json:"category"`
	RuleID    string     `json:"rule_id"`
	Points    int        `json:"points"`
	IssuedBy  string     `json:"issued_by"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`

	PenaltyLevel  int        `json:"penalty_level"`
	Penalty       string     `json:"penalty"`
	PenaltyBlocks []string   `json:"penalty_blocks"`
	PenaltyEndsAt *time.Time `json:"penalty_ends_at,omitempty"`
}

const strikeColumns = `id, user_id, category, rule_id, points, issued_by, created_at, expires_at, revoked_at,
	penalty_level, penalty_name, penalty_blocks, penalty_ends_at`

type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func history(ctx context.Context, q querier, userID string) ([]Strike, error) {
	rows, err := q.Query(ctx, `SELECT `+strikeColumns+` FROM strikes WHERE user_id = $1 ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Strike])
}

func (s *Store) Strikes(ctx context.Context, userID string) ([]Strike, error) {
	return history(ctx, s.db, userID)
}

func replay(rules policy.Strikes, h []Strike) []policy.Penalty {
	in := make([]policy.Strike, len(h))
	for i, k := range h {
		in[i] = policy.Strike{Points: k.Points, CreatedAt: k.CreatedAt, ExpiresAt: k.ExpiresAt, Revoked: k.RevokedAt != nil}
	}
	return rules.Replay(in)
}

type newStrike struct {
	userID, category, ruleID string
	points                   int
	eventID                  *string
	caseID                   *int64
	issuedBy                 string
}

// strike adds a strike and the penalty it leads to. It returns false if the
// category's cooldown absorbed it.
//
// The account lock is essential. Escalation reads the history and then writes to
// it, so without the lock two concurrent strikes would each see the other missing
// and both hand out a first-offence penalty.
func (s *Store) strike(ctx context.Context, tx pgx.Tx, n newStrike) (bool, error) {
	if err := lockAccount(ctx, tx, n.userID); err != nil {
		return false, err
	}
	now, err := dbNow(ctx, tx)
	if err != nil {
		return false, err
	}
	h, err := history(ctx, tx, n.userID)
	if err != nil {
		return false, err
	}
	for _, k := range h {
		// A violation confirmed by a moderator is only the same offence if the
		// earlier strike was at least as big. Otherwise a trivial automatic strike
		// would shield the account from a serious one.
		absorbs := n.caseID == nil || k.Points >= n.points
		if absorbs && k.Category == n.category && k.RevokedAt == nil && now.Sub(k.CreatedAt) < s.strikes.Cooldown {
			return false, nil
		}
	}

	cur := Strike{Points: n.points, CreatedAt: now, ExpiresAt: now.Add(s.strikes.TTL)}
	penalties := replay(s.strikes, append(h, cur))
	p := penalties[len(penalties)-1]
	if p.Blocks == nil {
		p.Blocks = []string{}
	}
	var id int64
	err = tx.QueryRow(ctx, `
		INSERT INTO strikes (user_id, category, rule_id, points, event_id, case_id, issued_by, created_at, expires_at,
		                     penalty_level, penalty_name, penalty_blocks, penalty_ends_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13) RETURNING id`,
		n.userID, n.category, n.ruleID, n.points, n.eventID, n.caseID, n.issuedBy, cur.CreatedAt, cur.ExpiresAt,
		p.Level, p.Name, p.Blocks, p.EndsAt).Scan(&id)
	if err != nil {
		return false, err
	}
	detail := map[string]any{"strike_id": id, "category": n.category, "rule_id": n.ruleID, "points": n.points,
		"penalty": p.Name, "penalty_ends_at": p.EndsAt}
	if err := accountChanged(ctx, tx, "strike.issued", n.userID, detail); err != nil {
		return false, err
	}
	return true, audit(ctx, tx, n.issuedBy, "strike.issued", n.userID, detail)
}

// revoke cancels a strike and lightens every later penalty it had made harsher.
func (s *Store) revoke(ctx context.Context, tx pgx.Tx, userID string, strikeID int64, actor string) error {
	if err := lockAccount(ctx, tx, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE strikes SET revoked_at = clock_timestamp() WHERE id = $1 AND revoked_at IS NULL`, strikeID); err != nil {
		return err
	}
	h, err := history(ctx, tx, userID)
	if err != nil {
		return err
	}
	for i, p := range replay(s.strikes, h) {
		// Only ever lighten. If the ladder was made stricter since these strikes
		// were issued, someone's successful appeal must not raise their penalties.
		if h[i].RevokedAt != nil || p.Level >= h[i].PenaltyLevel {
			continue
		}
		if p.Blocks == nil {
			p.Blocks = []string{}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE strikes SET penalty_level = $2, penalty_name = $3, penalty_blocks = $4, penalty_ends_at = $5
			WHERE id = $1`, h[i].ID, p.Level, p.Name, p.Blocks, p.EndsAt); err != nil {
			return err
		}
	}
	detail := map[string]any{"strike_id": strikeID}
	if err := accountChanged(ctx, tx, "strike.revoked", userID, detail); err != nil {
		return err
	}
	return audit(ctx, tx, actor, "strike.revoked", userID, detail)
}

func lockAccount(ctx context.Context, tx pgx.Tx, userID string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO accounts (user_id) VALUES ($1) ON CONFLICT DO NOTHING`, userID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT 1 FROM accounts WHERE user_id = $1 FOR UPDATE`, userID)
	return err
}

// accountChanged bumps the version and queues a message, in the caller's transaction.
func accountChanged(ctx context.Context, tx pgx.Tx, kind, userID string, detail map[string]any) error {
	var version int64
	if err := tx.QueryRow(ctx,
		`UPDATE accounts SET version = version + 1 WHERE user_id = $1 RETURNING version`, userID).Scan(&version); err != nil {
		return err
	}
	payload := map[string]any{"user_id": userID, "account_version": version, "detail": detail}
	_, err := tx.Exec(ctx, `INSERT INTO outbox (kind, user_id, payload) VALUES ($1, $2, $3)`, kind, userID, payload)
	return err
}

type Restriction struct {
	Capability string     `json:"capability"`
	Until      *time.Time `json:"until,omitempty"` // absent means permanent
}

type Permissions struct {
	UserID       string        `json:"user_id"`
	Version      int64         `json:"version"`
	CanComment   bool          `json:"can_comment"`
	CanGoLive    bool          `json:"can_go_live"`
	Restrictions []Restriction `json:"restrictions"`
}

// Permissions derives what an account may do from its active penalties.
func (s *Store) Permissions(ctx context.Context, userID string) (Permissions, error) {
	p := Permissions{UserID: userID, CanComment: true, CanGoLive: true, Restrictions: []Restriction{}}
	// One statement, so the version and the restrictions come from one snapshot.
	rows, err := s.db.Query(ctx, `
		SELECT a.version, r.capability, r.until
		FROM accounts a
		LEFT JOIN LATERAL (
			SELECT b AS capability,
			       CASE WHEN bool_or(penalty_ends_at IS NULL) THEN NULL ELSE max(penalty_ends_at) END AS until
			FROM strikes, unnest(penalty_blocks) b
			WHERE user_id = a.user_id AND revoked_at IS NULL
			  AND (penalty_ends_at IS NULL OR penalty_ends_at > clock_timestamp())
			GROUP BY b ORDER BY b
		) r ON true
		WHERE a.user_id = $1`, userID)
	if err != nil {
		return p, err
	}
	var capability *string
	var until *time.Time
	_, err = pgx.ForEachRow(rows, []any{&p.Version, &capability, &until}, func() error {
		if capability == nil {
			return nil
		}
		switch *capability {
		case policy.Comment:
			p.CanComment = false
		case policy.GoLive:
			p.CanGoLive = false
		default:
			return fmt.Errorf("unknown capability %q", *capability)
		}
		p.Restrictions = append(p.Restrictions, Restriction{*capability, until})
		return nil
	})
	return p, err
}
