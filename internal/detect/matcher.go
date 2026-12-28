package detect

import (
	"slices"
	"strings"
	"unicode"
)

// Matcher finds every blocklist term in a text in one pass (Aho-Corasick), so
// the cost depends on the length of the text and not on the number of terms.
// It is immutable after NewMatcher and safe for concurrent use.
//
// The automaton sees only letters, without spaces, so moving the word breaks
// around does not hide a term. Whether the breaks are acceptable is checked
// afterwards, for each candidate; see pattern.fits.
type Matcher struct {
	nodes []node
}

type node struct {
	next map[rune]int32
	fail int32
	// terms are the terms ending here. Several can share their letters.
	terms []pattern
	// out is the nearest node on the fail chain with a term; 0 if none. Without
	// it, every letter would have to walk the whole fail chain.
	out int32
}

type pattern struct {
	category string
	letters  []letter
}

// letter is one letter of a text, and where it stands in its word.
type letter struct {
	r       rune
	gap     bool // a word break comes just before it
	shared  bool // it ends one word and starts the next: the m in "dm me"
	end     bool // last letter of a word
	alone   bool // a word by itself
	spelled bool // part of a spelled-out run such as "s c a m"
}

// letters strings words together. A letter doubled across a word break is
// collapsed, as Normalize does within words: "dm me" and "dmme" must agree.
func letters(words []string) []letter {
	var out []letter
	for i := 0; i < len(words); {
		n := spelledOut(words[i:])
		run := n > 0
		n = max(n, 1)
		hasLetter := false
		if run {
			// Leetspeak was left alone in one-character words; see cleanWord.
			hasLetter = slices.ContainsFunc(words[i:i+n], func(w string) bool { return strings.ContainsFunc(w, unicode.IsLetter) })
		}
		for _, w := range words[i : i+n] {
			rs := []rune(w)
			for j, r := range rs {
				if m, ok := leet[r]; ok && hasLetter {
					r = m
				}
				l := letter{r: r, gap: j == 0, end: j == len(rs)-1, alone: len(rs) == 1, spelled: run}
				if k := len(out) - 1; j == 0 && k >= 0 && out[k].r == r && !(r >= '0' && r <= '9') {
					p := &out[k]
					p.shared, p.end = true, true
					p.alone, p.spelled = p.alone || l.alone, p.spelled || l.spelled
					continue
				}
				out = append(out, l)
			}
		}
		i += n
	}
	return out
}

// fits reports whether text, which has the pattern's letters, is the pattern as
// whole words. Inside it, breaks may be missing ("freecoins"), but extra ones
// count only between spelled-out letters: "s c a m" is scam and "sc am" is not.
func (p pattern) fits(text []letter) bool {
	first, last := text[0], len(text)-1
	if !(first.gap || first.shared) || !text[last].end || (last == 0 && !first.alone) {
		return false
	}
	for i := 1; i <= last; i++ {
		t, want := text[i], p.letters[i]
		if t.gap && !want.gap && !(t.spelled && text[i-1].spelled) {
			return false
		}
		// The last letter may be shared with the word after the term.
		if t.shared && !want.shared && !t.spelled && i != last {
			return false
		}
	}
	return true
}

// NewMatcher takes blocklist terms grouped by category.
func NewMatcher(terms map[string][]string) *Matcher {
	m := &Matcher{nodes: []node{{next: map[rune]int32{}}}}
	for category, list := range terms {
		for _, t := range list {
			// Joined first, so that a term written "s.c.a.m" is an ordinary word.
			if ls := letters(joinSpelledOut(splitWords(t))); len(ls) > 0 {
				m.insert(pattern{category, ls})
			}
		}
	}
	m.link()
	return m
}

func (m *Matcher) insert(p pattern) {
	cur := int32(0)
	for _, l := range p.letters {
		nxt, ok := m.nodes[cur].next[l.r]
		if !ok {
			nxt = int32(len(m.nodes))
			m.nodes = append(m.nodes, node{next: map[rune]int32{}})
			m.nodes[cur].next[l.r] = nxt
		}
		cur = nxt
	}
	m.nodes[cur].terms = append(m.nodes[cur].terms, p)
}

// link computes fail and out links breadth-first, so a node's fail target (which
// is always shallower) is complete before it is used.
func (m *Matcher) link() {
	queue := []int32{0}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for r, child := range m.nodes[cur].next {
			if cur != 0 {
				m.nodes[child].fail = m.step(m.nodes[cur].fail, r)
			}
			f := m.nodes[child].fail
			if len(m.nodes[f].terms) > 0 {
				m.nodes[child].out = f
			} else {
				m.nodes[child].out = m.nodes[f].out
			}
			queue = append(queue, child)
		}
	}
}

func (m *Matcher) step(cur int32, r rune) int32 {
	for {
		if nxt, ok := m.nodes[cur].next[r]; ok {
			return nxt
		}
		if cur == 0 {
			return 0
		}
		cur = m.nodes[cur].fail
	}
}

// Match returns how many times each category was hit.
func (m *Matcher) Match(text string) map[string]int { return m.match(splitWords(text)) }

func (m *Matcher) match(words []string) map[string]int {
	var hits map[string]int
	text := letters(words)
	cur := int32(0)
	for i, l := range text {
		cur = m.step(cur, l.r)
		for n := cur; n != 0; n = m.nodes[n].out {
			terms := m.nodes[n].terms
			for j, p := range terms {
				span := text[i+1-len(p.letters) : i+1]
				// One stretch of text is one hit, however many spellings of it are listed.
				if !p.fits(span) || slices.ContainsFunc(terms[:j], func(q pattern) bool { return q.category == p.category && q.fits(span) }) {
					continue
				}
				if hits == nil {
					hits = map[string]int{}
				}
				hits[p.category]++
			}
		}
	}
	return hits
}
