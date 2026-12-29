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

// NewStore returns the task store over db. When db is non-nil, grace must be
// at least one millisecond (sweep rounds to whole milliseconds).
func NewStore(db *store.DB, grace time.Duration) *Store {
	if db != nil && grace < time.Millisecond {
		panic("tasks: grace must be at least 1ms")
	}
	return &Store{db: db, channels: channels.NewStore(db), messages: messages.NewStore(db), grace: grace, batch: 100, sweeps: 10}
}

// exec runs one statement on e and returns the number of rows it affected.
func (s *Store) exec(ctx context.Context, e interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, op, stmt string, args []any,
) (int, error) {
	res, err := e.ExecContext(ctx, stmt, args...)
	if err != nil {
		return 0, s.db.Describe(op, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, s.db.Describe(op, err)
	}
	return int(n), nil
}

// Item is a revision and, when Derived, the fields derived from the list's present state.
type Item struct {
	messages.TaskRevision
	Derived             bool
	Depth, CommentCount int
	Ready               bool
	Blocked             bool   // with Derived: an open blocked_by target, readable or not (task-33)
	readyUnblocked      bool   // Ready if Blocked were false; lets Show reconcile Blocked/Ready with OpenBlockers
	Refs                []Ref  // set by Show
	OpenBlockers        []Link // set by Show on a Derived item (task-23)
	Blocks              []Link // set by Show on a Derived item (task-23)
}

// Link is a task and its list.
type Link struct{ Task, List int64 }

// Ref is a reference as its reader sees it (task-23).
type Ref struct {
	Type            string
	Task, List      int64  // List is 0 unless the reader may read the target
	Subject, Status string // of a readable target; Status is "" on a comment
	Missing         bool   // the target has no row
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

// blockedSQL is the SQL condition that the task of head alias h is blocked: its
// current revision has a blocked_by reference to a task that exists, is not a
// comment and is open, in whatever live list (task-33, task-41, channel-12). No access is
// involved, and no target's status leaves the database. It binds its argument,
// so its text goes where q is.
func blockedSQL(q *dialect.Binder, h string) string {
	return "EXISTS (SELECT 1 FROM task_revision_refs f JOIN tasks b ON b.id = f.target_id" +
		" JOIN channels bc ON bc.id = b.channel_id AND bc.live_name IS NOT NULL" +
		" WHERE f.task_id = " + h + ".id AND f.revision = " + h + ".revision AND f.ref_type = 'blocked_by'" +
		" AND b.is_comment = " + q.Bind(q.D.Bool(false)) + " AND b.status NOT IN ('completed', 'rejected'))"
}

// skeleton reads every non-comment task of the list, without its text.
func (s *Store) skeleton(ctx context.Context, q dialect.Queryer, list int64) ([]Node, error) {
	b := &dialect.Binder{D: s.db.Dialect()}
	// The values are bound in the order of the text. A task with no priority
	// sorts after priority 4 (task-35).
	stmt := "SELECT h.id, h.parent_id, h.rank_key, h.status, h.owner_id, h.revision, m.size_bytes, COALESCE(h.priority, 5)," +
		" CASE WHEN " + blockedSQL(b, "h") + " THEN 1 ELSE 0 END,"
	stmt += " CASE WHEN h.deferred = " + b.Bind(b.D.Bool(true)) + " OR h.deferred_until IS NOT NULL THEN 1 ELSE 0 END" +
		" FROM tasks h JOIN messages m ON m.task_id = h.id AND m.task_revision = h.revision"
	stmt += " WHERE h.channel_id = " + b.Bind(list) + " AND h.is_comment = " + b.Bind(b.D.Bool(false))
	rows, err := q.QueryContext(ctx, stmt, b.Args...)
	if err != nil {
		return nil, s.db.Describe("tasks: skeleton", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Node
	for rows.Next() {
		var n Node
		var parent, owner sql.NullInt64
		var blocked, deferred int
		if err := rows.Scan(&n.ID, &parent, &n.Rank, &n.Status, &owner, &n.Revision, &n.Size, &n.Priority, &blocked, &deferred); err != nil {
			return nil, s.db.Describe("tasks: skeleton scan", err)
		}
		n.Parent, n.Owner, n.Blocked = parent.Int64, owner.Int64, blocked == 1
		n.Deferred = deferred == 1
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
		n, _ := t.Node(r.TaskID)
		it.Depth, it.Blocked = t.Depth(r.TaskID), n.Blocked
		it.readyUnblocked = t.startableUnblocked(r.TaskID, 0) && !t.Hidden(r.TaskID)
		it.Ready = !n.Blocked && it.readyUnblocked
	}
	return it
}
