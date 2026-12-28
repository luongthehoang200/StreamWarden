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
		if got := m.Match(text)["x"]; got != want {
			t.Errorf("%q: %d hits, want %d", text, got, want)
		}
	}
}

func TestMatcherSeesThroughMovedWordBreaks(t *testing.T) {
	m := NewMatcher(map[string][]string{
		"scam": {"free coins"}, "ad": {"dm me on telegram"}, "word": {"scam"}, "number": {"100"},
	})
	for text, want := range map[string]string{
		"f.r.e.e c.o.i.n.s":         "scam",
		"f r e e   c o i n s":       "scam",
		"F.R.3.3 coins":             "scam",
		"free c.o.i.n.s 4 u":        "scam", // the run goes on after the term
		"i 2 f r e e c 0 i n s":     "scam", // and starts before it
		"get freecoins now":         "scam",
		"d m m e on telegram":       "ad", // the doubled m spans two words
		"dmmeontelegram":            "ad",
		"dm me ontelegram":          "ad",
		"a s c a m":                 "word",
		"1 0 0":                     "number",
		"freecoinsurance":           "",
		"carefree coins":            "",
		"sc am":                     "", // two real words, not a spelled-out one
		"disc a member":             "",
		"these are free, coin shop": "",
	} {
		wantHits := map[string]int{}
		if want != "" {
			wantHits[want] = 1
		}
		if got := m.Match(text); !maps.Equal(got, wantHits) {
			t.Errorf("%q: got %v, want %v", text, got, wantHits)
		}
	}
}

func TestTermInTwoCategoriesHitsBoth(t *testing.T) {
	m := NewMatcher(map[string][]string{"a": {"free coins", "FREE COINS"}, "b": {"free coins"}})
	if got, want := m.Match("free coins"), map[string]int{"a": 1, "b": 1}; !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// The automaton must agree with the obvious slow search on random input. A tiny
// alphabet makes overlapping terms and fail links common. No two of the words run
// together into a third, because the matcher sees through that and the slow search
// does not.
func TestMatcherAgreesWithNaiveSearch(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	phrase := func(maxWords int) string {
		var words []string
		for range 1 + r.IntN(maxWords) {
			words = append(words, []string{"ab", "aba", "bab", "cab", "cac"}[r.IntN(5)])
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
				m.Match("hey everyone welcome to the stream, hope you are all having a great day")
			}
		})
	}
}
