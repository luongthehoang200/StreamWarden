package detect

// Matcher finds every blocklist term in a text in one pass (Aho-Corasick), so
// the cost depends on the length of the text and not on the number of terms.
// It is immutable after NewMatcher and safe for concurrent use.
type Matcher struct {
	nodes []node
}

type node struct {
	next map[byte]int32
	fail int32
	// hit is the category of the term ending here; "" if none.
	hit string
	// out is the nearest node on the fail chain with a hit; 0 if none. Without
	// it, every byte would have to walk the whole fail chain.
	out int32
}

// NewMatcher takes blocklist terms grouped by category.
func NewMatcher(terms map[string][]string) *Matcher {
	m := &Matcher{nodes: []node{{next: map[byte]int32{}}}}
	for category, list := range terms {
		for _, t := range list {
			if t = Normalize(t); t != "" {
				// The spaces make a term match whole words only.
				m.insert(" "+t+" ", category)
			}
		}
	}
	m.link()
	return m
}

func (m *Matcher) insert(s, category string) {
	cur := int32(0)
	for i := 0; i < len(s); i++ {
		nxt, ok := m.nodes[cur].next[s[i]]
		if !ok {
			nxt = int32(len(m.nodes))
			m.nodes = append(m.nodes, node{next: map[byte]int32{}})
			m.nodes[cur].next[s[i]] = nxt
		}
		cur = nxt
	}
	m.nodes[cur].hit = category
}

// link computes fail and out links breadth-first, so a node's fail target (which
// is always shallower) is complete before it is used.
func (m *Matcher) link() {
	queue := []int32{0}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for b, child := range m.nodes[cur].next {
			if cur != 0 {
				m.nodes[child].fail = m.step(m.nodes[cur].fail, b)
			}
			f := m.nodes[child].fail
			if m.nodes[f].hit != "" {
				m.nodes[child].out = f
			} else {
				m.nodes[child].out = m.nodes[f].out
			}
			queue = append(queue, child)
		}
	}
}

func (m *Matcher) step(cur int32, b byte) int32 {
	for {
		if nxt, ok := m.nodes[cur].next[b]; ok {
			return nxt
		}
		if cur == 0 {
			return 0
		}
		cur = m.nodes[cur].fail
	}
}

// Match returns how many times each category was hit. The input must already be
// normalized.
func (m *Matcher) Match(normalized string) map[string]int {
	var hits map[string]int
	cur := int32(0)
	visit := func(b byte) {
		cur = m.step(cur, b)
		for n := cur; n != 0; n = m.nodes[n].out {
			if c := m.nodes[n].hit; c != "" {
				if hits == nil {
					hits = map[string]int{}
				}
				hits[c]++
			}
		}
	}
	visit(' ')
	for i := 0; i < len(normalized); i++ {
		visit(normalized[i])
	}
	visit(' ')
	return hits
}
