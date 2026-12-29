package search

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// ancestors is the number of tasks that can be above an item: a comment on a
// task at the depth of 8 (task-20).
const ancestors = 8

// flaggedPosition is added to the seq of a flagged hit in a position
// (Params.Before and next). Every seq is below it.
const flaggedPosition = int64(1) << 53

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
		kinds = append(kinds, branch(b, p, unmarked, "search_items s JOIN messages m ON m.search_id = s.id", nil))
	}
	if wants(kindMemory) {
		kinds = append(kinds, branch(b, p, "CASE WHEN h.flagged_at IS NULL THEN 0 ELSE 1 END AS flagged, CAST(h.pruned AS INTEGER) AS pruned",
			"search_items s JOIN memories h ON h.search_id = s.id"+
				" JOIN messages m ON m.memory_id = h.id AND m.memory_revision = h.revision",
			func() []string {
				where := tagged(b, p.Tags)
				// A pruned memory does not exist for an agent (memory-41).
				if p.Caller.Kind() != access.Human {
					where = append(where, "h.pruned = "+b.Bind(d.Bool(false)))
				}
				return where
			}))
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
		kinds = append(kinds, branch(b, p, unmarked, from, func() []string {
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

	stmt := "SELECT x.seq, x.channel_id, x.points, x.flagged, x.pruned FROM (" + strings.Join(kinds, " UNION ALL ") + ") x"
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
	// Every flagged hit comes after every other one (memory-33).
	switch {
	case p.Before >= flaggedPosition:
		stmt += " AND x.flagged = 1 AND x.seq < " + b.Bind(p.Before-flaggedPosition)
	case p.Before > 0:
		stmt += " AND (x.flagged = 1 OR x.seq < " + b.Bind(p.Before) + ")"
	}
	// seq follows the time order and is unique (search-17).
	order := "x.flagged, x.points DESC, x.seq DESC"
	if p.newest() {
		order = "x.flagged, x.seq DESC"
	}
	stmt += " ORDER BY " + order + d.Limit(b.Bind(p.Limit+1))
	return stmt, b.Args
}

// unmarked is the marks of a kind that is never flagged or pruned.
const unmarked = "0 AS flagged, 0 AS pruned"

// branch is one kind's SELECT. marks is its columns flagged and pruned, each 1
// or 0; from joins the search row s to the message m of the item's current
// revision. Neither binds anything. filter gives the kind's own conditions. The
// score comes from the item alone (search-13).
func branch(b *dialect.Binder, p Params, marks, from string, filter func() []string) string {
	points := "0"
	if p.Query != nil {
		points = b.D.WordsScore(b, "s.words", *p.Query)
	}
	stmt := "SELECT m.seq, m.channel_id, m.sender_id, m.created_at, " + points + " AS points, " + marks + " FROM " + from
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
