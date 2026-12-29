package words

import (
	"errors"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	maxQueryWords  = 32
	minPrefixRunes = 3
	maxOracleBytes = 4000 // what Oracle takes in one bound string
)

// ErrQuery is the one refusal of a query. It never repeats the query.
var ErrQuery = errors.New("words: the query has no word, more than 32 words, a prefix under 3 characters, or is too long")

// term is a bare word (one s token), a phrase (x tokens) or a prefix (one x
// token).
type term struct {
	tokens []string
	prefix bool
}

// Query is a parsed query.
type Query struct {
	terms []term // none when a word is too long to index
}

// Parse reads a query: words, "phrases" and prefixes*, all of which must
// match. Every other character, a quote without a partner included, only
// separates words.
func Parse(query string) (Query, error) {
	var q Query
	count, nothing := 0, false
	add := func(prefix bool, tokens ...string) {
		for _, token := range tokens {
			if token == "" {
				nothing = true
				return
			}
		}
		q.terms = append(q.terms, term{tokens: tokens, prefix: prefix})
	}
	parts := strings.Split(norm.NFC.String(query), `"`)
	for i, part := range parts {
		quoted := i%2 == 1 && i < len(parts)-1
		locs := wordPattern.FindAllStringIndex(part, -1)
		count += len(locs)
		var phrase []string
		for j, loc := range locs {
			raw, end := part[loc[0]:loc[1]], loc[1]
			x, s := mark(raw)
			// A * counts only directly after a word and before a separator
			// or the end.
			starred := end < len(part) && part[end] == '*' && (j+1 == len(locs) || locs[j+1][0] != end+1)
			switch {
			case quoted:
				phrase = append(phrase, x)
			case starred:
				if utf8.RuneCountInString(strings.ToLower(raw)) < minPrefixRunes {
					return Query{}, ErrQuery
				}
				add(true, x)
			default:
				add(false, s)
			}
		}
		if len(phrase) > 0 {
			add(false, phrase...)
		}
	}
	if count == 0 || count > maxQueryWords || len(q.Oracle()) > maxOracleBytes {
		return Query{}, ErrQuery
	}
	// After the refusals: ErrQuery wins.
	if nothing {
		q.terms = nil
	}
	return q, nil
}

// MatchesNothing reports a query that holds a word too long to index. Such a
// query is answered without a statement.
func (q Query) MatchesNothing() bool { return len(q.terms) == 0 }

// Postgres returns the query as a tsquery literal, empty (which matches
// nothing) when the query matches nothing.
func (q Query) Postgres() string {
	terms := make([]string, len(q.terms))
	for i, t := range q.terms {
		switch {
		case t.prefix:
			terms[i] = "'" + t.tokens[0] + "':*"
		case len(t.tokens) > 1:
			terms[i] = "('" + strings.Join(t.tokens, "' <-> '") + "')"
		default:
			terms[i] = "'" + t.tokens[0] + "'"
		}
	}
	return strings.Join(terms, " & ")
}

// Oracle returns the query as a CONTAINS query template, empty when the query
// matches nothing. Every word and phrase is in braces, because a marked word
// can spell an operator (syn); a prefix cannot be in braces and always starts
// with x. DEFINESCORE makes every term's score its number of matches in the
// row. Without it, a query with a prefix scores a row the index has not taken
// up yet by how many other rows, of any team, hold the row's words, whatever
// the template's algorithm says.
func (q Query) Oracle() string {
	if len(q.terms) == 0 {
		return ""
	}
	terms := make([]string, len(q.terms))
	for i, t := range q.terms {
		if t.prefix {
			terms[i] = t.tokens[0] + "%"
		} else {
			terms[i] = "{" + strings.Join(t.tokens, " ") + "}"
		}
		terms[i] = "DEFINESCORE(" + terms[i] + ", OCCURRENCE)"
	}
	return `<query><textquery>` + strings.Join(terms, " AND ") +
		`</textquery><score datatype="INTEGER" algorithm="COUNT"/></query>`
}
