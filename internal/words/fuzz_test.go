package words

import (
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

var asciiWords = regexp.MustCompile(`[a-z0-9]+`)

func FuzzWords(f *testing.F) {
	f.Add("Deploying the r\u00e9sum\u00e9s", `"deploy guide" run e159*`)
	f.Add("zoo \u0130 \u0939\u093f\u0928\u094d\u0926\u0940 \u90e8\u7f72", "ties' cries yyy* \u2019s")
	f.Add("e\u0301\u0338=\u0338\xff\xfe", "\"*\u0301\"abc*")
	f.Fuzz(func(t *testing.T, a, b string) {
		text := Prepare(a, b)
		q, err := Parse(b)
		forms := []string{text.Postgres(), text.Oracle()}
		if err == nil {
			forms = append(forms, q.Postgres(), q.Oracle())
		}
		for _, form := range forms {
			if strings.IndexFunc(form, func(r rune) bool { return r >= utf8.RuneSelf }) >= 0 {
				t.Errorf("form is not ASCII: %q", form)
			}
			for _, w := range asciiWords.FindAllString(form, -1) {
				if len(w) > 225 {
					t.Errorf("word of %d bytes: %q", len(w), w)
				}
			}
		}
		n := 0
		for i := range a {
			if i > 0 {
				n = i
			}
		}
		if !strings.HasPrefix(encode(a), encode(a[:n])) {
			t.Errorf("encode(%q) does not begin with encode(%q)", a, a[:n])
		}
		if got := q.Snippet(a, b); len(got) > 300 || !utf8.ValidString(got) {
			t.Errorf("snippet of %d bytes, valid %v", len(got), utf8.ValidString(got))
		}
	})
}
