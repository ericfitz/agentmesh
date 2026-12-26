package tasks

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Store reads and writes the tasks of task lists. It decides no access: the
// caller does, before it calls.
type Store struct {
	db       *store.DB
	channels *channels.Store
	messages *messages.Store
	grace    time.Duration // how long an owner without a lease may be away (task-15)
	// shortcut: a sweep takes 100 tasks and Current gives a list 10 sweeps;
	// raise them if a list can have more than 1000 tasks due at once.
	batch, sweeps int
}

// NewStore returns the task store over db.
func NewStore(db *store.DB, grace time.Duration) *Store {
	return &Store{db: db, channels: channels.NewStore(db), messages: messages.NewStore(db), grace: grace, batch: 100, sweeps: 10}
}

// Item is a revision and, when Derived, the fields derived from the list's present state.
type Item struct {
	messages.TaskRevision
	Derived             bool
	Depth, CommentCount int
	Ready               bool
}

// Refusal is a rule refusal: validation on Member with Word as the reason, or,
// when Member is "", a conflict whose fixed word is Word.
type Refusal struct{ Member, Word string }

func (r *Refusal) Error() string {
	if r.Member == "" {
		return "tasks: conflict: " + r.Word
	}
	return "tasks: invalid " + r.Member + ": " + r.Word
}

// Owner reports whether p may name id as an owner: it exists, is not retired,
// is an agent or a human, and is visible to p (task-11, access-30). The four
// refusals are one false.
func (s *Store) Owner(ctx context.Context, q dialect.Queryer, p access.Principal, id int64) (bool, error) {
	v, err := idrow.View(ctx, q, s.db.Dialect(), id)
	if errors.Is(err, ports.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !v.Retired() && (v.Kind() == access.Agent || v.Kind() == access.Human) && channels.GranteeVisible(p, v), nil
}

// skeleton reads every non-comment task of the list, without its text.
func (s *Store) skeleton(ctx context.Context, q dialect.Queryer, list int64) ([]Node, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	rows, err := q.QueryContext(ctx, "SELECT h.id, h.parent_id, h.rank_key, h.status, h.owner_id, h.revision, m.size_bytes"+ //nolint:gosec // dialect text only; values are bound
		" FROM tasks h JOIN messages m ON m.task_id = h.id AND m.task_revision = h.revision"+
		" WHERE h.channel_id = "+p(1)+" AND h.is_comment = "+p(2), list, d.Bool(false))
	if err != nil {
		return nil, s.db.Describe("tasks: skeleton", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Node
	for rows.Next() {
		var n Node
		var parent, owner sql.NullInt64
		if err := rows.Scan(&n.ID, &parent, &n.Rank, &n.Status, &owner, &n.Revision, &n.Size); err != nil {
			return nil, s.db.Describe("tasks: skeleton scan", err)
		}
		n.Parent, n.Owner = parent.Int64, owner.Int64
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, s.db.Describe("tasks: skeleton", err)
	}
	return out, nil
}

// derive adds the derived fields to a list's current revision. A comment has
// no depth and is never ready (task-41).
func derive(t *Tree, r messages.TaskRevision, comments int) Item {
	it := Item{TaskRevision: r, Derived: true, CommentCount: comments}
	if !r.Comment {
		it.Depth, it.Ready = t.Depth(r.TaskID), t.Ready(r.TaskID, 0)
	}
	return it
}
