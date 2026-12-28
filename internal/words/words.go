// Package words turns text and search queries into ASCII words, once for both
// database engines (docs/contract/search.md, search-14 and search-16). Neither
// engine's own splitting, case or accent rules then apply, and no operator of
// either engine can come from a caller's text.
package words

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/blevesearch/snowballstem"
	"github.com/blevesearch/snowballstem/english"
	"golang.org/x/text/unicode/norm"
)

const (
	// A longer word takes its place but is not indexed.
	maxWordBytes = 64
	// shortcut: Postgres keeps positions only up to this, and at most 256 for a
	// word, so a phrase late in a very long item, or one with a very common
	// word, is not found reliably; upgrade when items that long matter.
	maxPosition = 16383
	// gap stands on Oracle for a place without a word, and between the x and
	// the s words. No prepared word starts with g.
	gap = "g"
)

var wordPattern = regexp.MustCompile(`[\p{L}\p{Nd}\p{M}]+`)

// word is one word of a text in its two marked forms, both empty when the word
// is too long to index.
type word struct {
	x, s string // as written and stemmed
	at   int    // byte offset in the NFC form of the text
}

// encode writes a lowercased word in ASCII: a to y and the digits stay, z is
// doubled, and any other rune is z and its six-digit hexadecimal code point.
// A prefix of a word therefore encodes to a prefix of its encoding.
func encode(w string) string {
	const hex = "0123456789abcdef"
	var b strings.Builder
	for _, r := range w {
		switch {
		case r >= 'a' && r <= 'y', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == 'z':
			b.WriteString("zz")
		default:
			b.WriteByte('z')
			for shift := 20; shift >= 0; shift -= 4 {
				b.WriteByte(hex[r>>shift&0xf])
			}
		}
	}
	return b.String()
}

// stem returns the English stem of a lowercased word.
//
// shortcut: a change of the stemmer or of the word rules needs every row
// prepared again (until the first release the database is recreated); add a
// rebuild after it.
func stem(w string) string {
	env := snowballstem.NewEnv(w)
	english.Stem(env)
	return env.Current()
}

// mark returns the two forms of a word of NFC text.
func mark(raw string) (x, s string) {
	w := strings.ToLower(raw)
	if len(w) > maxWordBytes {
		return "", ""
	}
	return "x" + encode(w), "s" + encode(stem(w))
}

func analyze(text string) []word {
	text = norm.NFC.String(text)
	var out []word
	for _, loc := range wordPattern.FindAllStringIndex(text, -1) {
		x, s := mark(text[loc[0]:loc[1]])
		out = append(out, word{x: x, s: s, at: loc[0]})
	}
	return out
}

// Text is an item's prepared words. Its zero value holds none.
type Text struct{ words []word }

// Prepare prepares an item's subject and content, with an empty place between
// them so that no phrase matches across the two.
func Prepare(subject, content string) Text {
	return Text{append(append(analyze(subject), word{}), analyze(content)...)}
}

// Postgres returns the words as a tsvector literal with positions.
func (t Text) Postgres() string {
	positions := map[string][]string{}
	for i, w := range t.words {
		if w.x == "" {
			continue
		}
		for _, token := range [2]string{w.x, w.s} {
			list := positions[token]
			if i < maxPosition {
				list = append(list, strconv.Itoa(i+1))
			}
			positions[token] = list
		}
	}
	var out []string
	for _, token := range slices.Sorted(maps.Keys(positions)) {
		entry := "'" + token + "'"
		if list := positions[token]; len(list) > 0 {
			entry += ":" + strings.Join(list, ",")
		}
		out = append(out, entry)
	}
	return strings.Join(out, " ")
}

// Oracle returns the x words in order, a separator, then the s words. It is
// never empty.
func (t Text) Oracle() string {
	x := make([]string, len(t.words))
	s := make([]string, len(t.words))
	for i, w := range t.words {
		x[i], s[i] = w.x, w.s
		if w.x == "" {
			x[i], s[i] = gap, gap
		}
	}
	return strings.Join(slices.Concat(x, []string{gap}, s), " ")
}
