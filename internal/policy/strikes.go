package policy

import (
	"errors"
	"fmt"
	"slices"
	"time"
)

// Capabilities a penalty can take away.
const (
	Comment = "comment"
	GoLive  = "go_live"
)

// Strikes configures how strikes turn into penalties.
type Strikes struct {
	TTL time.Duration `yaml:"ttl"` // strikes stop counting after this long
	// Cooldown: at most one strike per account and category in this period. A
	// burst of 50 spam comments is one offence, not 50. A violation confirmed by a
	// moderator still counts if it has more points than the strikes before it.
	Cooldown time.Duration `yaml:"cooldown"`
	Ladder   []Step        `yaml:"ladder"` // ascending by Points
}

// Step applies once an account's active points reach Points.
type Step struct {
	Points   int           `yaml:"points"`
	Name     string        `yaml:"name"`
	Blocks   []string      `yaml:"blocks"`
	Duration time.Duration `yaml:"duration"` // zero means permanent
}

// Strike is the part of a stored strike that determines penalties.
type Strike struct {
	Points    int
	CreatedAt time.Time
	ExpiresAt time.Time
	Revoked   bool
}

// Penalty is what one strike cost. Level 0 means nothing.
type Penalty struct {
	Level  int // 1-based position on the ladder
	Name   string
	Blocks []string
	EndsAt *time.Time // nil means permanent
}

// Replay recomputes the penalty of every strike from the whole history, oldest
// first. Because penalties are a pure function of the strikes, overturning an old
// strike on appeal is simple: mark it revoked and replay. Every later penalty
// that was harsher because of it comes out lighter.
func (s Strikes) Replay(history []Strike) []Penalty {
	out := make([]Penalty, len(history))
	for i, cur := range history {
		if cur.Revoked {
			continue
		}
		active := 0
		for _, prev := range history[:i+1] {
			if !prev.Revoked && prev.ExpiresAt.After(cur.CreatedAt) {
				active += prev.Points
			}
		}
		out[i] = s.penalty(active, cur.CreatedAt)
	}
	return out
}

func (s Strikes) penalty(points int, at time.Time) Penalty {
	var p Penalty
	for i, step := range s.Ladder {
		if points < step.Points {
			break
		}
		p = Penalty{Level: i + 1, Name: step.Name, Blocks: step.Blocks}
		if step.Duration > 0 {
			end := at.Add(step.Duration)
			p.EndsAt = &end
		}
	}
	return p
}

func (s Strikes) validate() error {
	if s.TTL <= 0 || s.Cooldown < 0 || len(s.Ladder) == 0 {
		return errors.New("strikes need a positive ttl, a non-negative cooldown and a ladder")
	}
	for i, step := range s.Ladder {
		if step.Name == "" || step.Points <= 0 || step.Duration < 0 || (i > 0 && step.Points <= s.Ladder[i-1].Points) {
			return fmt.Errorf("ladder step %d: needs a name and strictly increasing positive points", i+1)
		}
		for _, b := range step.Blocks {
			if !slices.Contains([]string{Comment, GoLive}, b) {
				return fmt.Errorf("ladder step %d: unknown capability %q", i+1, b)
			}
		}
	}
	return nil
}
