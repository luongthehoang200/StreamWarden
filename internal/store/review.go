package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type Case struct {
	ID             int64           `json:"id"`
	UserID         string          `json:"user_id"`
	RoomID         string          `json:"room_id"`
	Category       string          `json:"category"`
	RuleID         string          `json:"rule_id"`
	Points         int             `json:"points"`
	Hits           int             `json:"hits"`
	Evidence       json.RawMessage `json:"evidence"`
	DueAt          time.Time       `json:"due_at"`
	LeaseToken     string          `json:"lease_token"`
	LeaseExpiresAt time.Time       `json:"lease_expires_at"`
}

// ClaimCase hands the most urgent case to a moderator for the length of a lease.
//
// Ordering by due_at (creation time + the rule's SLA) instead of by severity means
// urgent cases go first, yet a minor case can never be starved: it becomes the
// earliest deadline eventually. SKIP LOCKED lets moderators claim concurrently
// without waiting for each other or getting the same case. If a moderator walks
// away, the lease runs out and the case is handed out again.
func (s *Store) ClaimCase(ctx context.Context, moderator string, lease time.Duration) (*Case, error) {
	rows, err := s.db.Query(ctx, `
		WITH next AS MATERIALIZED (
			SELECT id FROM cases
			WHERE status = 'open' OR (status = 'claimed' AND lease_expires_at < clock_timestamp())
			ORDER BY due_at LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE cases c SET status = 'claimed', claimed_by = $1, lease_token = gen_random_uuid(),
		                   lease_expires_at = clock_timestamp() + make_interval(secs => $2)
		FROM next WHERE c.id = next.id
		RETURNING c.id, c.user_id, c.room_id, c.category, c.rule_id, c.points, c.hits, c.evidence, c.due_at,
		          c.lease_token::text, c.lease_expires_at`, moderator, lease.Seconds())
	if err != nil {
		return nil, err
	}
	c, err := pgx.CollectExactlyOneRow(rows, pgx.RowToAddrOfStructByPos[Case])
	return c, notFound(err)
}

// ResolveCase records a verdict, and a strike if it was a violation. The lease
// token is a fencing token: if the case was handed to someone else in the
// meantime, the late verdict is rejected instead of overwriting theirs.
func (s *Store) ResolveCase(ctx context.Context, id int64, leaseToken, moderator, verdict string) (userID string, changed bool, err error) {
	err = s.tx(ctx, func(tx pgx.Tx) error {
		var category, rule string
		var points int
		err := tx.QueryRow(ctx, `
			UPDATE cases SET status = 'resolved', verdict = $4, resolved_at = clock_timestamp()
			WHERE id = $1 AND status = 'claimed' AND lease_token::text = $2 AND claimed_by = $3
			RETURNING user_id, category, rule_id, points`,
			id, leaseToken, moderator, verdict).Scan(&userID, &category, &rule, &points)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if err := audit(ctx, tx, moderator, "case.resolved", userID, map[string]any{"case_id": id, "verdict": verdict}); err != nil {
			return err
		}
		if verdict != "violation" {
			return nil
		}
		changed, err = s.strike(ctx, tx, newStrike{
			userID: userID, category: category, ruleID: rule, points: points, caseID: &id, issuedBy: moderator,
		})
		return err
	})
	return userID, changed, err
}

type Appeal struct {
	ID        int64     `json:"id"`
	StrikeID  int64     `json:"strike_id"`
	UserID    string    `json:"user_id"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
}

// OpenAppeal files an appeal. Each strike can be appealed once, by its owner.
func (s *Store) OpenAppeal(ctx context.Context, strikeID int64, userID, reason string) (id int64, err error) {
	err = s.db.QueryRow(ctx, `
		INSERT INTO appeals (strike_id, reason)
		SELECT id, $3 FROM strikes WHERE id = $1 AND user_id = $2
		RETURNING id`, strikeID, userID, reason).Scan(&id)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation
		return 0, ErrConflict
	}
	return id, notFound(err)
}

func (s *Store) Appeals(ctx context.Context) ([]Appeal, error) {
	rows, err := s.db.Query(ctx, `
		SELECT a.id, a.strike_id, k.user_id, a.reason, a.created_at
		FROM appeals a JOIN strikes k ON k.id = a.strike_id
		WHERE a.verdict IS NULL ORDER BY a.created_at LIMIT 100`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Appeal])
}

// DecideAppeal closes an appeal. The moderator who issued the strike may not
// judge the appeal against it.
func (s *Store) DecideAppeal(ctx context.Context, id int64, moderator, verdict string) (userID string, changed bool, err error) {
	err = s.tx(ctx, func(tx pgx.Tx) error {
		var strikeID int64
		var issuedBy string
		var decided *string
		err := tx.QueryRow(ctx, `
			SELECT a.strike_id, a.verdict, k.user_id, k.issued_by
			FROM appeals a JOIN strikes k ON k.id = a.strike_id
			WHERE a.id = $1 FOR UPDATE OF a`, id).Scan(&strikeID, &decided, &userID, &issuedBy)
		switch {
		case err != nil:
			return notFound(err)
		case decided != nil:
			return ErrConflict
		case issuedBy == moderator:
			return ErrForbidden
		}
		if _, err := tx.Exec(ctx, `
			UPDATE appeals SET verdict = $2, decided_by = $3, decided_at = clock_timestamp() WHERE id = $1`,
			id, verdict, moderator); err != nil {
			return err
		}
		if err := audit(ctx, tx, moderator, "appeal."+verdict, userID, map[string]any{"appeal_id": id, "strike_id": strikeID}); err != nil {
			return err
		}
		if verdict != "overturned" {
			return nil
		}
		changed = true
		return s.revoke(ctx, tx, userID, strikeID, moderator)
	})
	return userID, changed, err
}
