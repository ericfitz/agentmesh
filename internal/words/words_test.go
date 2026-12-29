package words

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// xWords lists the x words in order, in their encoded form; "" is a place
// without a word.
func xWords(text string) []string {
	var out []string
	for _, w := range analyze(text) {
		out = append(out, w.x)
	}
	return out
}

func x(words ...string) []string {
	for i, w := range words {
		if w != "" {
			words[i] = "x" + w
		}
	}
	return words
}

func TestRule_search_16(t *testing.T) {
	a64 := strings.Repeat("a", 64)
	for _, c := range []struct {
		text string
		want []string
	}{
		{"R\u00e9sum\u00e9", x("rz0000e9sumz0000e9")},
		{"Re\u0301sume\u0301", x("rz0000e9sumz0000e9")},
		{"don't", x("don", "t")},
		{"v1.2_b", x("v1", "2", "b")},
		{"\u0939\u093f\u0928\u094d\u0926\u0940", x("z000939z00093fz000928z00094dz000926z000940")},
		{"\u0130", x("i")},
		{"zoo", x("zzoo")},
		{"x\u00b2y", x("x", "y")}, // a superscript two is not a digit
		{a64 + " " + a64 + "a b", x(a64, "", "b")},
		{strings.Repeat("\u00e9", 33), x("")}, // 66 bytes
	} {
		if got := xWords(c.text); !slices.Equal(got, c.want) {
			t.Errorf("words of %q = %q, want %q", c.text, got, c.want)
		}
	}
	long := Prepare("", "a "+a64+"a b")
	if got, want := long.Postgres(), "'sa':2 'sb':4 'xa':2 'xb':4"; got != want {
		t.Errorf("Postgres() = %q, want %q", got, want)
	}
	if got, want := long.Oracle(), "g xa g xb g g sa g sb"; got != want {
		t.Errorf("Oracle() = %q, want %q", got, want)
	}
}

func TestPrepare_Gap(t *testing.T) {
	p := Prepare("deploys now", "guides")
	if got, want := p.Postgres(), "'sdeploy':1 'sguid':4 'snow':2 'xdeploys':1 'xguides':4 'xnow':2"; got != want {
		t.Errorf("Postgres() = %q, want %q", got, want)
	}
	if got, want := p.Oracle(), "xdeploys xnow g xguides g sdeploy snow g sguid"; got != want {
		t.Errorf("Oracle() = %q, want %q", got, want)
	}
	if got := (Text{}).Oracle(); got != "g" {
		t.Errorf("zero Text Oracle() = %q", got)
	}
}

func TestPrepare_PositionLimit(t *testing.T) {
	got := Prepare("", strings.Repeat("a ", 16381)+"b c").Postgres()
	for _, want := range []string{"'xb':16383 ", "'xc'"} {
		if !strings.Contains(got, want) {
			t.Errorf("Postgres() lacks %q", want)
		}
	}
	if strings.Contains(got, "16384") {
		t.Error("Postgres() writes a position over 16383")
	}
}

// oracleQuery is the template for terms, joined by AND.
func oracleQuery(terms string) string {
	terms = "DEFINESCORE(" + strings.ReplaceAll(terms, " AND ", ", OCCURRENCE) AND DEFINESCORE(") + ", OCCURRENCE)"
	return `<query><textquery>` + terms + `</textquery><score datatype="INTEGER" algorithm="COUNT"/></query>`
}

func TestRule_search_14(t *testing.T) {
	for _, c := range []struct{ query, postgres, oracle string }{
		{"running", "'srun'", "{srun}"},
		{"Running guides", "'srun' & 'sguid'", "{srun} AND {sguid}"},
		{`"running"`, "'xrunning'", "{xrunning}"},
		{"running*", "'xrunning':*", "xrunning%"},
		{`"deploy guide" run e159*`, "('xdeploy' <-> 'xguide') & 'srun' & 'xe159':*", "{xdeploy xguide} AND {srun} AND xe159%"},
		{`"deploy gui*"`, "('xdeploy' <-> 'xgui')", "{xdeploy xgui}"},
		{"foo*bar", "'sfoo' & 'sbar'", "{sfoo} AND {sbar}"},
		{"* foo", "'sfoo'", "{sfoo}"},
		{"foo**", "'xfoo':*", "xfoo%"},
		{`"open`, "'sopen'", "{sopen}"},
		{`"" open`, "'sopen'", "{sopen}"},
		{`a"*`, "'sa'", "{sa}"},
		{"and near syn", "'sand' & 'snear' & 'ssyn'", "{sand} AND {snear} AND {ssyn}"},
		{"{a} & !b | c:* %d%", "'sa' & 'sb' & 'sc' & 'sd'", "{sa} AND {sb} AND {sc} AND {sd}"},
		{"syn*", "'xsyn':*", "xsyn%"},
		{strings.Repeat("a ", 32), strings.Repeat("'sa' & ", 31) + "'sa'", strings.Repeat("{sa} AND ", 31) + "{sa}"},
	} {
		q, err := Parse(c.query)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.query, err)
			continue
		}
		if got := q.Postgres(); got != c.postgres {
			t.Errorf("Parse(%q).Postgres() = %q, want %q", c.query, got, c.postgres)
		}
		if got, want := q.Oracle(), oracleQuery(c.oracle); got != want {
			t.Errorf("Parse(%q).Oracle() = %q, want %q", c.query, got, want)
		}
		if q.MatchesNothing() {
			t.Errorf("Parse(%q) matches nothing", c.query)
		}
	}

	long := strings.Repeat(strings.Repeat("\u00e9", 32)+" ", 32)
	a65 := strings.Repeat("a", 65)
	for _, query := range []string{
		"", "!!!", `""`, "ab*", "\u00e9\u00e9*", strings.Repeat("a ", 33),
		long,                                 // the Oracle form passes 4000 bytes
		a65 + " ab*",                         // ErrQuery wins
		a65 + " " + long[:len(long)-65],      // ErrQuery wins: 31 long words still pass 4000
		`"` + strings.Repeat("a ", 33) + `"`, // phrase words count
	} {
		if _, err := Parse(query); !errors.Is(err, ErrQuery) {
			t.Errorf("Parse(%q) = %v, want ErrQuery", query, err)
		}
	}

	for _, query := range []string{a65, `"a ` + a65 + `"`, a65 + "*", "b " + a65, strings.Repeat("z", 1024)} {
		q, err := Parse(query)
		if err != nil || !q.MatchesNothing() || q.Postgres() != "" || q.Oracle() != "" {
			t.Errorf("Parse(%q) = %v, matches nothing %v", query, err, q.MatchesNothing())
		}
	}
}

// The cases of testdata/matches.json also run through both engines; here a
// term matches when the subject or the content holds it.
func TestMatches(t *testing.T) {
	data, err := os.ReadFile("testdata/matches.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Subject, Content, Query string
		Matches                 bool
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		q, err := Parse(c.Query)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.Query, err)
			continue
		}
		got := !q.MatchesNothing()
		for _, one := range q.terms {
			single := Query{terms: []term{one}}
			got = got && (single.find(c.Subject) >= 0 || single.find(c.Content) >= 0)
		}
		if got != c.Matches {
			t.Errorf("%q in (%q, %q) = %v, want %v", c.Query, c.Subject, c.Content, got, c.Matches)
		}
	}
}

func TestSnippet(t *testing.T) {
	parse := func(query string) Query {
		q, err := Parse(query)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := parse("needle")
	filler := strings.Repeat("hay ", 8192) // 32 KB
	accents := strings.Repeat("e\u0301", 4000)
	for name, c := range map[string]struct {
		q                Query
		subject, content string
		holds            string
		prefix           string
	}{
		"middle":       {q: q, content: filler + "needles " + filler, holds: "hay needles hay"},
		"start":        {q: q, content: "needle " + filler, prefix: "needle hay"},
		"end":          {q: q, content: filler + "needle", holds: "hay needle"},
		"decomposed":   {q: parse("\"caf\u00e9 noir\""), content: accents + " cafe\u0301 noir " + accents, holds: "cafe\u0301 noir"},
		"subject only": {q: q, subject: filler + "needle", content: filler, holds: "hay needle"},
		"content wins": {q: q, subject: "needle subject", content: "the needle content", prefix: "the needle"},
		"no match":     {q: q, subject: "subject", content: "body " + filler, prefix: "body hay"},
		"zero query":   {content: "body " + filler, prefix: "body hay"},
		"no content":   {q: parse("absent"), subject: "the subject", prefix: "the subject"},
		"runes":        {content: "a" + strings.Repeat("\u754c", 200), prefix: "a\u754c"},
	} {
		got := c.q.Snippet(c.subject, c.content)
		if len(got) > 300 || !utf8.ValidString(got) {
			t.Errorf("%s: %d bytes, valid %v", name, len(got), utf8.ValidString(got))
		}
		if !strings.Contains(got, c.holds) || !strings.HasPrefix(got, c.prefix) {
			t.Errorf("%s: %q", name, got)
		}
		if !strings.Contains(c.content, got) && !strings.Contains(c.subject, got) {
			t.Errorf("%s: not original text: %q", name, got)
		}
	}
}
