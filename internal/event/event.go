// Package event defines what producers send to the moderation pipeline.
package event

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

type Type string

const (
	Comment      Type = "comment"       // UserID posted Text in RoomID
	ViewerReport Type = "viewer_report" // ReporterID reported UserID's stream
	ModelScore   Type = "model_score"   // an upstream model scored UserID's stream for Label
)

// Event is one thing that happened in a LIVE room. UserID is always the
// account that would be penalised, whatever the type.
type Event struct {
	ID         string  `json:"id"` // chosen by the producer; the idempotency key
	Type       Type    `json:"type"`
	RoomID     string  `json:"room_id"`
	UserID     string  `json:"user_id"`
	ReporterID string  `json:"reporter_id,omitempty"`
	Text       string  `json:"text,omitempty"`
	Label      string  `json:"label,omitempty"`
	Score      float64 `json:"score,omitempty"`

	// ReceivedAt is stamped once by the API and travels with the message, so a
	// redelivered event lands in the same sliding window as the first time.
	ReceivedAt time.Time `json:"received_at"`
}

const (
	maxID   = 128
	maxText = 2000
)

func (e Event) Validate() error {
	for name, v := range map[string]string{"id": e.ID, "room_id": e.RoomID, "user_id": e.UserID} {
		if v == "" || len(v) > maxID {
			return fmt.Errorf("%s must be 1-%d bytes", name, maxID)
		}
	}
	// Postgres cannot store NUL. If one got through, every write for the event
	// would fail, and abusive text could dodge moderation by including one.
	for _, v := range []string{e.ID, e.RoomID, e.UserID, e.ReporterID, e.Label, e.Text} {
		if strings.ContainsRune(v, 0) {
			return errors.New("NUL characters are not allowed")
		}
	}
	switch e.Type {
	case Comment:
		if e.Text == "" || len(e.Text) > maxText {
			return fmt.Errorf("text must be 1-%d bytes", maxText)
		}
	case ViewerReport:
		if e.ReporterID == "" || len(e.ReporterID) > maxID {
			return fmt.Errorf("reporter_id must be 1-%d bytes", maxID)
		}
		if e.ReporterID == e.UserID {
			return errors.New("reporter_id and user_id must differ")
		}
	case ModelScore:
		if e.Label == "" || len(e.Label) > maxID {
			return fmt.Errorf("label must be 1-%d bytes", maxID)
		}
		if e.Score < 0 || e.Score > 1 {
			return errors.New("score must be between 0 and 1")
		}
	default:
		return fmt.Errorf("unknown type %q", e.Type)
	}
	return nil
}
