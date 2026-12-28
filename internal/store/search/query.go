package search

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// ancestors is the number of tasks that can be above an item: a comment on a
// task at the depth of 8 (task-20).
const ancestors = 8

// statement is the one statement of a search, or "" when the filters leave no
// kind to read. Every value is bound in the order of the text.
func statement(d dialect.Dialect, p Params) (string, []any) {
	b := &dialect.Binder{D: d}
	// Only a memory has tags.
	wants := func(kind string) bool {
		return (len(p.Kinds) == 0 || slices.Contains(p.Kinds, kind)) && (len(p.Tags) == 0 || kind == kindMemory)
	}
	var kinds []string
	if wants(kindChat) {
		kinds = append(kinds, branch(b, p, "search_items s JOIN messages m ON m.search_id = s.id", nil))
	}
	if wants(kindMemory) {
		kinds = append(kinds, branch(b, p, "search_items s JOIN memories h ON h.search_id = s.id"+
			" JOIN messages m ON m.memory_id = h.id AND m.memory_revision = h.revision",
			func() []string { return tagged(b, p.Tags) }))
	}
	if wants(kindTask) {
		from := "search_items s JOIN tasks t ON t.search_id = s.id" +
			" JOIN messages m ON m.task_id = t.id AND m.task_revision = t.revision"
		chain := []string{"t"}
		if !p.Deferred {
			for i := range ancestors {
				a := "a" + strconv.Itoa(i+1)
				from += " LEFT JOIN tasks " + a + " ON " + a + ".id = " + chain[i] + ".parent_id"
				chain = append(chain, a)
			}
		}
		kinds = append(kinds, branch(b, p, from, func() []string {
			var where []string
			if !p.Comments {
				where = append(where, "t.is_comment = "+b.Bind(d.Bool(false)))
			}
			if !p.Deferred {
				// task-52: neither the item nor a task above it is deferred
				// now. A missing ancestor has both columns NULL.
				for _, a := range chain {
					where = append(where, "("+a+".deferred IS NULL OR "+a+".deferred = "+b.Bind(d.Bool(false))+")",
						"("+a+".deferred_until IS NULL OR "+a+".deferred_until <= "+d.Now()+")")
				}
			}
			return where
		}))
	}
	if len(kinds) == 0 {
		return "", nil
	}

	stmt := "SELECT x.seq, x.channel_id, x.points FROM (" + strings.Join(kinds, " UNION ALL ") + ") x"
	stmt += " JOIN " + channels.LiveView(b) + " v ON v.id = x.channel_id"
	stmt += " WHERE " + channels.Condition(b, p.Caller, p.Settings, true)
	if len(p.Channels) > 0 {
		in := make([]string, len(p.Channels))
		for i, id := range p.Channels {
			in[i] = b.Bind(id)
		}
		stmt += " AND x.channel_id IN (" + strings.Join(in, ", ") + ")"
	}
	if p.Sender != nil {
		stmt += " AND x.sender_id = " + b.Bind(*p.Sender)
	}
	at := func(op string, t *time.Time) {
		if t != nil {
			stmt += " AND x.created_at " + op + " " + d.TimeParam(b.Bind(t.UTC().Truncate(time.Millisecond)))
		}
	}
	at(">=", p.Since)
	at("<=", p.Until)
	if p.Before > 0 {
		stmt += " AND x.seq < " + b.Bind(p.Before)
	}
	// seq follows the time order and is unique (search-17).
	order := "x.points DESC, x.seq DESC"
	if p.newest() {
		order = "x.seq DESC"
	}
	stmt += " ORDER BY " + order + d.Limit(b.Bind(p.Limit+1))
	return stmt, b.Args
}

// branch is one kind's SELECT. from joins the search row s to the message m of
// the item's current revision and binds nothing; filter gives the kind's own
// conditions. The score comes from the item alone (search-13).
func branch(b *dialect.Binder, p Params, from string, filter func() []string) string {
	points := "0"
	if p.Query != nil {
		points = b.D.WordsScore(b, "s.words", *p.Query)
	}
	stmt := "SELECT m.seq, m.channel_id, m.sender_id, m.created_at, " + points + " AS points FROM " + from
	var where []string
	if p.Query != nil {
		where = append(where, b.D.WordsMatch(b, "s.words", *p.Query))
	}
	if filter != nil {
		where = append(where, filter()...)
	}
	if len(where) > 0 {
		stmt += " WHERE " + strings.Join(where, " AND ")
	}
	return stmt
}

// tagged is one condition for each pattern on the memory's current tags
// (search-12). A prefix is a range, so no character of it is a wildcard; a tag
// holds nothing above 'z'.
func tagged(b *dialect.Binder, patterns []string) []string {
	var where []string
	for _, pattern := range patterns {
		cond := "EXISTS (SELECT 1 FROM memory_revision_tags g WHERE g.memory_id = h.id AND g.revision = h.revision AND "
		if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
			cond += "g.tag >= " + b.Bind(prefix)
			cond += " AND g.tag < " + b.Bind(prefix+"{")
		} else {
			cond += "g.tag = " + b.Bind(pattern)
		}
		where = append(where, cond+")")
	}
	return where
}
