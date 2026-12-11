// Package policy decides what to do about signals, and what a strike costs.
// Everything here is pure: no clock, no I/O.
package policy

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/luongthehoang200/streamwarden/internal/detect"
)

type Action string

const (
	Allow   Action = "allow"
	Review  Action = "review"  // send to a human
	Enforce Action = "enforce" // strike the account immediately
)

func (a Action) rank() int { return slices.Index([]Action{Allow, Review, Enforce}, a) }

// Rule fires when a matching signal reaches Min.
type Rule struct {
	ID       string        `yaml:"id"`
	Signal   string        `yaml:"signal"`
	Category string        `yaml:"category"`
	Min      float64       `yaml:"min"`
	Action   Action        `yaml:"action"`
	Points   int           `yaml:"points"` // strike size if enforced, or confirmed by a reviewer
	SLA      time.Duration `yaml:"sla"`    // how soon a human must look (review rules)
}

type Policy struct {
	Version string              `yaml:"version"`
	Terms   map[string][]string `yaml:"terms"`
	Rules   []Rule              `yaml:"rules"`
	Strikes Strikes             `yaml:"strikes"`
}

// Outcome is the verdict on one event. Rule is the zero value when Action is Allow.
type Outcome struct {
	Action Action
	Rule   Rule
}

// Evaluate returns the most severe rule that fires: enforce beats review, then
// more points win, then the earlier rule.
func (p *Policy) Evaluate(signals []detect.Signal) Outcome {
	best := Outcome{Action: Allow}
	for _, r := range p.Rules {
		for _, s := range signals {
			if s.Name != r.Signal || s.Category != r.Category || s.Value < r.Min {
				continue
			}
			if r.Action.rank() > best.Action.rank() ||
				(r.Action == best.Action && r.Points > best.Rule.Points) {
				best = Outcome{r.Action, r}
			}
		}
	}
	return best
}

func Load(path string) (*Policy, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var p Policy
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true) // a misspelled field must not silently disable a rule
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := p.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &p, nil
}

func (p *Policy) validate() error {
	if p.Version == "" {
		return errors.New("version is required")
	}
	signals := []string{detect.Keyword, detect.Flood, detect.Coordinated, detect.Reports, detect.Model}
	seen := map[string]bool{}
	for _, r := range p.Rules {
		switch {
		case r.ID == "" || seen[r.ID]:
			return fmt.Errorf("rule id %q is empty or duplicated", r.ID)
		case !slices.Contains(signals, r.Signal):
			return fmt.Errorf("rule %s: unknown signal %q", r.ID, r.Signal)
		case r.Category == "":
			return fmt.Errorf("rule %s: category is required", r.ID)
		case r.Min <= 0:
			return fmt.Errorf("rule %s: min must be positive", r.ID)
		case r.Action != Review && r.Action != Enforce:
			return fmt.Errorf("rule %s: action must be review or enforce", r.ID)
		case r.Points <= 0:
			return fmt.Errorf("rule %s: points must be positive", r.ID)
		case r.Action == Review && r.SLA <= 0:
			return fmt.Errorf("rule %s: review rules need an sla", r.ID)
		}
		seen[r.ID] = true
	}
	return p.Strikes.validate()
}
