package detect

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

var leet = map[rune]rune{
	'0': 'o', '1': 'i', '3': 'e', '4': 'a', '5': 's', '7': 't', '@': 'a', '$': 's', '!': 'i',
}

// Normalize reduces text to lower-case words separated by single spaces, undoing
// common evasion tricks:
//
//	"FR33 c0ins"     -> "fre coins"   (leetspeak, then doubled letters collapsed)
//	"s.c.a.m"        -> "scam"        (single letters joined)
//	"scaaaam"        -> "scam"
//	"ｓｃａｍ", "scám" -> "scam"        (full-width forms, accents, zero-width chars)
//
// Doubled letters are collapsed in blocklist terms too, so "free" still matches
// itself. Words are kept apart, so "class act" never matches a term hidden
// across or inside its words.
func Normalize(s string) string {
	var words []string
	var word []rune
	flush := func() {
		if w := cleanWord(word); w != "" {
			words = append(words, w)
		}
		word = word[:0]
	}
	for _, r := range norm.NFKD.String(s) {
		r = unicode.ToLower(r)
		switch {
		case unicode.Is(unicode.Mn, r), unicode.Is(unicode.Cf, r):
			// Accents and invisible characters vanish without splitting the word.
		case unicode.IsLetter(r), unicode.IsDigit(r), leet[r] != 0:
			word = append(word, r)
		default:
			flush()
		}
	}
	flush()
	return strings.Join(joinSpelledOut(words), " ")
}

// cleanWord maps leetspeak and collapses repeats. A word with no letters is left
// alone: "100" is a number, not "ioo".
func cleanWord(w []rune) string {
	// Trailing "!" is punctuation far more often than it is a letter.
	for len(w) > 0 && w[len(w)-1] == '!' {
		w = w[:len(w)-1]
	}
	hasLetter := false
	for _, r := range w {
		if unicode.IsLetter(r) {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return string(w)
	}
	out := make([]rune, 0, len(w))
	for _, r := range w {
		if m, ok := leet[r]; ok {
			r = m
		}
		if len(out) == 0 || out[len(out)-1] != r {
			out = append(out, r)
		}
	}
	return string(out)
}

// joinSpelledOut merges runs of three or more one-letter words: "s c a m" -> "scam".
func joinSpelledOut(words []string) []string {
	out := words[:0:0]
	for i := 0; i < len(words); {
		j := i
		for j < len(words) && len([]rune(words[j])) == 1 {
			j++
		}
		if j-i >= 3 {
			out = append(out, cleanWord([]rune(strings.Join(words[i:j], ""))))
			i = j
			continue
		}
		out = append(out, words[i])
		i++
	}
	return out
}
