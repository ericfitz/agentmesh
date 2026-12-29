// Package search finds chat messages, memories and tasks by their words, and
// memories by their tags, among what the caller may read (search-01, search-10
// to search-21).
//
// One statement starts from the live items and filters by channels.Condition
// before the order and the limit, so an unreadable item changes no hit, score,
// order or next; every channel on the page is then decided again with
// access.MayRead. A query, its words and an engine's error text are never
// logged or returned. Flagged memories come last (memory-33), and an agent's
// statement leaves pruned ones out (memory-41).
package search

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/words"
)

// maxLimit is the largest page (search-10).
const maxLimit = 50

// The kinds of searchable item (search-01).
const (
	kindChat   = "chat"
	kindMemory = "memory"
	kindTask   = "task"
)

// Params is one search. Caller and Settings always come from the request.
type Params struct {
	Caller       access.Principal
	Settings     access.Settings
	Query        *words.Query // nil: tags only
	Kinds        []string     // empty: all
	Channels     []int64
	Tags         []string // patterns, lowercase
	Sender       *int64
	Since, Until *time.Time // both inclusive
	Comments     bool
	Deferred     bool
	Newest       bool
	Before       int64 // newest only: next of the page before; 0: the first
	Limit        int
}

// Hit is one item found.
type Hit struct {
	Message   messages.Message // the current revision's
	Score     float64
	Incorrect bool // a flagged memory
	Pruned    bool // a pruned memory: only a human finds one (memory-41)
}

// Store searches.
type Store struct {
	db       *store.DB
	channels *channels.Store
	messages *messages.Store
}

// NewStore returns the search store over db.
func NewStore(db *store.DB, ch *channels.Store, m *messages.Store) *Store {
	return &Store{db: db, channels: ch, messages: m}
}

var errParams = errors.New("search: invalid parameters")

// newest reports the order by time, the only one without a query (search-17).
func (p Params) newest() bool { return p.Newest || p.Query == nil }

func (p Params) check() error {
	// What a caller sees is what list_channels shows it, so the same
	// principals are refused.
	dec, err := access.Decide(&p.Caller, "list_channels", access.ServerFacts("list_channels"))
	if err != nil {
		return err
	}
	if !dec.Allowed() {
		return access.ErrBadPrincipal
	}
	if p.Limit < 1 || p.Limit > maxLimit || p.Before < 0 || (p.Before > 0 && !p.newest()) || (p.Query == nil && len(p.Tags) == 0) {
		return errParams
	}
	if slices.ContainsFunc(p.Kinds, func(k string) bool { return k != kindChat && k != kindMemory && k != kindTask }) ||
		slices.ContainsFunc(p.Tags, func(t string) bool { return t == "" || t == "*" }) {
		return errParams
	}
	return nil
}

type row struct {
	seq, channel int64
	score        float64
	flagged      int64 // 0 or 1
	pruned       int64 // 0 or 1
}

// Search returns one page of hits in order. next is, in the newest order, the
// position of the last row of the statement's page when more remain, else 0: it
// holds even when every hit of the page was dropped.
func (s *Store) Search(ctx context.Context, q dialect.Queryer, p Params) (hits []Hit, next int64, err error) {
	if err := p.check(); err != nil {
		return nil, 0, err
	}
	if p.Query != nil && p.Query.MatchesNothing() {
		return nil, 0, nil
	}
	stmt, args := statement(s.db.Dialect(), p)
	if stmt == "" {
		return nil, 0, nil
	}
	page, err := s.page(ctx, q, stmt, args)
	if err != nil {
		return nil, 0, err
	}
	if len(page) > p.Limit {
		page = page[:p.Limit]
		if p.newest() { // relevance order is one page (search-18)
			last := page[len(page)-1]
			next = last.seq + last.flagged*flaggedPosition
		}
	}
	hook.Reach(ctx, "search.before_read")

	// access.MayRead is the one decision point: the statement can only narrow.
	// shortcut: the page's channels are loaded one by one, load them together
	// when a page of 50 channels is too slow.
	readable := map[int64]bool{}
	seqs := make([]int64, len(page))
	for i, r := range page {
		seqs[i] = r.seq
		if _, done := readable[r.channel]; done {
			continue
		}
		ch, acl, _, err := s.channels.Load(ctx, q, p.Caller.IdentityID(), r.channel)
		if errors.Is(err, ports.ErrNotFound) {
			continue // deleted meanwhile
		}
		if err != nil {
			return nil, 0, err
		}
		readable[r.channel] = access.MayRead(p.Caller, ch.View, acl, p.Settings)
	}
	found, err := s.messages.BySeqs(ctx, q, seqs, func(ch int64) bool { return readable[ch] })
	if err != nil {
		return nil, 0, err
	}
	bySeq := make(map[int64]messages.Message, len(found))
	for _, m := range found {
		// Deleted is set when the revision went while BySeqs read it; a
		// redacted message has no text to find (search-21).
		if m.Deleted == nil && !m.Redacted {
			bySeq[m.Seq] = m
		}
	}
	for _, r := range page {
		if m, ok := bySeq[r.seq]; ok {
			hits = append(hits, Hit{Message: m, Score: r.score, Incorrect: r.flagged == 1, Pruned: r.pruned == 1})
		}
	}
	return hits, next, nil
}

func (s *Store) page(ctx context.Context, q dialect.Queryer, stmt string, args []any) ([]row, error) {
	rows, err := q.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, s.db.Describe("search: query", err)
	}
	defer func() { _ = rows.Close() }()
	var page []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.seq, &r.channel, &r.score, &r.flagged, &r.pruned); err != nil {
			return nil, s.db.Describe("search: scan", err)
		}
		page = append(page, r)
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("search: read", err)
	}
	if err := rows.Close(); err != nil {
		return nil, s.db.Describe("search: read", err)
	}
	return page, nil
}
