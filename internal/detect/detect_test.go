package detect

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"testing"
)

func TestNormalizeUndoesEvasion(t *testing.T) {
	for in, want := range map[string]string{
		"FR33 c0ins":           "fre coins",
		"free coins!!!":        "fre coins",
		"s.c.a.m":              "scam",
		"s c a m":              "scam",
		"scaaaaam":             "scam",
		"ｓｃａｍ":                 "scam",
		"sc​am":                "scam", // zero-width space
		"scám":                 "scam",
		"b-u-y followers":      "buy folowers",
		"I won 100 coins":      "i won 100 coins",
		"":                     "",
		"!!! ... ":             "",
		"chào bạn, xin chào 👋": "chao ban xin chao",
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMatcherWholeWordsOnly(t *testing.T) {
	m := NewMatcher(map[string][]string{"x": {"ass", "free coins"}})
	for text, want := range map[string]int{
		"class assignment": 0,
		"what an ass":      1,
		"ass ass":          2, // neighbours share the space between them
		"free coinsurance": 0,
		"FR33 C0INS now":   1,
	} {
		if got := m.Match(Normalize(text))["x"]; got != want {
			t.Errorf("%q: %d hits, want %d", text, got, want)
		}
	}
}

// The automaton must agree with the obvious slow search on random input. A tiny
// alphabet makes overlapping terms and fail links common.
func TestMatcherAgreesWithNaiveSearch(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	phrase := func(maxWords int) string {
		var words []string
		for range 1 + r.IntN(maxWords) {
			words = append(words, []string{"ab", "ba", "aba", "bab", "cab"}[r.IntN(5)])
		}
		return strings.Join(words, " ")
	}
	for range 2000 {
		terms, unique := map[string][]string{}, map[string]bool{}
		for i := range 4 {
			if p := phrase(3); !unique[p] {
				unique[p] = true
				terms[fmt.Sprint(i)] = []string{p}
			}
		}
		text, want := phrase(12), map[string]int{}
		padded := " " + text + " "
		for category, list := range terms {
			for i := range padded {
				if strings.HasPrefix(padded[i:], " "+list[0]+" ") {
					want[category]++
				}
			}
		}
		if got := NewMatcher(terms).Match(text); !maps.Equal(got, want) {
			t.Fatalf("terms %v, text %q: got %v, want %v", terms, text, got, want)
		}
	}
}

func FuzzNormalizeSpacing(f *testing.F) {
	f.Add("FR33 c0ins!!")
	f.Fuzz(func(t *testing.T, s string) {
		once := Normalize(s)
		if strings.HasPrefix(once, " ") || strings.HasSuffix(once, " ") || strings.Contains(once, "  ") {
			t.Fatalf("%q has stray spaces", once)
		}
	})
}

func BenchmarkDetectText(b *testing.B) {
	for _, n := range []int{10, 10_000} {
		terms := map[string][]string{"x": {}}
		for i := range n {
			terms["x"] = append(terms["x"], fmt.Sprintf("term%c%c%c phrase", 'a'+i%26, 'a'+i/26%26, 'a'+i/676%26))
		}
		m := NewMatcher(terms)
		b.Run(fmt.Sprintf("terms=%d", n), func(b *testing.B) {
			for b.Loop() {
				m.Match(Normalize("hey everyone welcome to the stream, hope you are all having a great day"))
			}
		})
	}
}
