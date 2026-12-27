package words

import (
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const snippetBytes = 300

// Snippet returns at most 300 bytes of the original text: around the first
// match in the content, else in the subject, else the start of the content, or
// of the subject when the content is empty.
func (q Query) Snippet(subject, content string) string {
	subject = strings.ToValidUTF8(subject, "")
	content = strings.ToValidUTF8(content, "")
	if at := q.find(content); at >= 0 {
		return cut(content, at)
	}
	if at := q.find(subject); at >= 0 {
		return cut(subject, at)
	}
	if content == "" {
		return cut(subject, 0)
	}
	return cut(content, 0)
}

// find returns where in text the first match of any term starts, or -1.
func (q Query) find(text string) int {
	if len(q.terms) == 0 {
		return -1
	}
	words := analyze(text)
	for i := range words {
		for _, t := range q.terms {
			if t.matches(words[i:]) {
				return original(text, words[i].at)
			}
		}
	}
	return -1
}

func (t term) matches(words []word) bool {
	if t.prefix {
		return strings.HasPrefix(words[0].x, t.tokens[0])
	}
	if len(words) < len(t.tokens) {
		return false
	}
	for i, token := range t.tokens {
		if token != words[i].x && token != words[i].s {
			return false
		}
	}
	return true
}

// original turns an offset in the NFC form of text into one in text.
func original(text string, at int) int {
	var it norm.Iter
	it.InitString(norm.NFC, text)
	for normalized := 0; !it.Done(); {
		pos := it.Pos()
		if normalized += len(it.Next()); normalized > at {
			return pos
		}
	}
	return len(text)
}

// cut returns whole runes of text, at most snippetBytes, with a third of them
// before at where the text allows it.
func cut(text string, at int) string {
	start := max(0, min(at-snippetBytes/3, len(text)-snippetBytes))
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	end := min(len(text), start+snippetBytes)
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[start:end]
}
