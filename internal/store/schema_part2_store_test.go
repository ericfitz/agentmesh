//go:build store

package store_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
)

// runtimeExec runs one statement as the runtime user, in its own transaction.
func runtimeExec(t *testing.T, env *storetest.Env, q string, args ...any) error {
	t.Helper()
	// Not t.Context(): it is canceled before cleanups, which also call this.
	_, err := env.DB.SQL().ExecContext(context.WithoutCancel(t.Context()), q, args...)
	return err
}

// wantErrClass fails unless err is of class want (nil for want means no error).
func wantErrClass(t *testing.T, env *storetest.Env, what string, err error, want dialect.Class) {
	t.Helper()
	switch {
	case want == dialect.Other && err == nil:
	case err == nil:
		t.Errorf("%s: stored, want class %v", what, want)
	case want == dialect.Other:
		t.Errorf("%s: %s, want it stored", what, safe(env.DB, err))
	case env.DB.Class(err) != want:
		t.Errorf("%s: class %v, want %v (%s)", what, env.DB.Class(err), want, safe(env.DB, err))
	}
}

// ok is the class that stands for "no error" in wantErrClass.
const ok = dialect.Other

// TestRule_identity_07_Seeded: the reserved server identity exists after the
// apply, once, of kind server and not an administrator; no token can be
// issued for it (identity-08).
func TestRule_identity_07_Seeded(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		rows, err := env.DB.SQL().QueryContext(t.Context(), //nolint:gosec // dialect placeholder; the value is bound
			"SELECT id, name, CASE WHEN admin = "+d.Placeholder(1)+" THEN 1 ELSE 0 END FROM identities WHERE kind = 'server'", d.Bool(true))
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = rows.Close() }()
		var ids []int64
		for rows.Next() {
			var id int64
			var name string
			var admin int
			if err := rows.Scan(&id, &name, &admin); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			if name != "server" || admin != 0 {
				t.Errorf("server-kind identity %q admin %d, want server and 0", name, admin)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if len(ids) != 1 {
			t.Fatalf("%d identities of kind server, want 1", len(ids))
		}
		var n int
		if err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM identities WHERE name = 'server'").Scan(&n); err != nil || n != 1 {
			t.Fatalf("identities named server: %d, %s; want 1", n, safe(env.DB, err))
		}
		_, hash, err := credential.New(credential.ServerToken)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := env.DB.SQL().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = tx.Rollback() }()
		if _, _, err := tokens.NewStore(env.DB).Insert(t.Context(), tx, ids[0], hash, time.Hour); !errors.Is(err, tokens.ErrNotIssuable) {
			t.Fatalf("Insert for the server identity = %s, want ErrNotIssuable", safe(env.DB, err))
		}
	})
}

// TestSchema_CountersClock: the seeded counters clock.
func TestSchema_CountersClock(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := productOwner(t, env)
		// The clock is the database's, not zero or in the future.
		var ahead, behind int
		q := "SELECT count(*) FROM counters WHERE last_created_at > " + env.DB.Dialect().Now()
		if err := x.Owner.QueryRowContext(t.Context(), q).Scan(&ahead); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		q = "SELECT count(*) FROM counters WHERE last_created_at < " + env.DB.Dialect().NowPlusMillis(env.DB.Dialect().Placeholder(1))
		if err := x.Owner.QueryRowContext(t.Context(), q, int64(-3600*24*365*1000)).Scan(&behind); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if ahead != 0 || behind != 0 {
			t.Fatalf("counters.last_created_at: %d rows ahead of the clock, %d over a year behind", ahead, behind)
		}
	})
}

// liveKey is one of the three tables with a derived key column: the key is
// the source column while the row is live and NULL once it is not, and the
// CHECK says so in both directions.
type liveKey struct {
	table string
	// source returns a fresh source value (a channel name, an identity id).
	source func(t *testing.T, env *storetest.Env) any
	// insert inserts a row with the source, the live value and, when dead,
	// the end timestamp (deleted_at, revoked_at).
	insert func(t *testing.T, env *storetest.Env, source, live any, dead bool) error
	// other returns a live value that is not the source's.
	other func(source any) any
	// column is the live column, for the messages.
	column string
}

func nowOrNull(env *storetest.Env, dead bool) string {
	if dead {
		return env.DB.Dialect().Now()
	}
	return "NULL"
}

func liveKeyTables() []liveKey {
	identity := func(t *testing.T, env *storetest.Env) any {
		return storetest.SeedIdentity(t, env, env.Unique("livekey"), access.Agent, false)
	}
	otherID := func(source any) any { return source.(int64) + 1_000_000 }
	return []liveKey{
		{
			table: "channels", column: "live_name",
			source: func(_ *testing.T, env *storetest.Env) any { return env.Unique("live") },
			insert: func(t *testing.T, env *storetest.Env, source, live any, dead bool) error {
				p := env.DB.Dialect().Placeholder
				q := "INSERT INTO channels (name, live_name, kind, created_at, deleted_at) VALUES (" + p(1) + ", " + p(2) + ", 'chat', " + //nolint:gosec // dialect text only; values are bound
					env.DB.Dialect().Now() + ", " + nowOrNull(env, dead) + ")"
				err := runtimeExec(t, env, q, source, live)
				t.Cleanup(func() { _ = runtimeExec(t, env, "DELETE FROM channels WHERE name = "+p(1), source) }) //nolint:gosec // dialect placeholder; the value is bound
				return err
			},
			other: func(source any) any { return source.(string) + "x" },
		},
		{
			table: "credentials", column: "live_identity_id",
			source: identity,
			insert: func(t *testing.T, env *storetest.Env, source, live any, dead bool) error {
				p := env.DB.Dialect().Placeholder
				q := "INSERT INTO credentials (identity_id, kind, secret_hash, created_at, revoked_at, live_identity_id) VALUES (" + p(1) + //nolint:gosec // dialect text only; values are bound
					", 'client_secret_basic', 'h', " + env.DB.Dialect().Now() + ", " + nowOrNull(env, dead) + ", " + p(2) + ")"
				err := runtimeExec(t, env, q, source, live)
				t.Cleanup(func() { _ = runtimeExec(t, env, "DELETE FROM credentials WHERE identity_id = "+p(1), source) }) //nolint:gosec // dialect placeholder; the value is bound
				return err
			},
			other: otherID,
		},
		{
			table: "reg_tokens", column: "live_identity_id",
			source: identity,
			insert: func(t *testing.T, env *storetest.Env, source, live any, dead bool) error {
				p := env.DB.Dialect().Placeholder
				q := "INSERT INTO reg_tokens (identity_id, token_hash, created_at, revoked_at, live_identity_id) VALUES (" + p(1) + ", " + p(2) + ", " + //nolint:gosec // dialect text only; values are bound
					env.DB.Dialect().Now() + ", " + nowOrNull(env, dead) + ", " + p(3) + ")"
				err := runtimeExec(t, env, q, source, env.Unique("hash"), live)
				t.Cleanup(func() { _ = runtimeExec(t, env, "DELETE FROM reg_tokens WHERE identity_id = "+p(1), source) }) //nolint:gosec // dialect placeholder; the value is bound
				return err
			},
			other: otherID,
		},
	}
}

// TestSchema_LiveKeyColumns: a derived key column lets many dead rows share
// a source and allows one live row; and the CHECK refuses every row whose
// key disagrees with its source and its end timestamp, NULL included (a CHECK
// passes when its expression is UNKNOWN, so the arms are written out).
func TestSchema_LiveKeyColumns(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		for _, lk := range liveKeyTables() {
			t.Run(lk.table, func(t *testing.T) {
				// Dead rows with NULL keys: any number for one source.
				src := lk.source(t, env)
				wantErrClass(t, env, "first dead row", lk.insert(t, env, src, nil, true), ok)
				wantErrClass(t, env, "second dead row", lk.insert(t, env, src, nil, true), ok)
				// One live row per source; a second is a unique violation.
				src = lk.source(t, env)
				wantErrClass(t, env, "first live row", lk.insert(t, env, src, src, false), ok)
				wantErrClass(t, env, "second live row", lk.insert(t, env, src, src, false), dialect.UniqueViolation)
				// Rows the CHECK refuses.
				src = lk.source(t, env)
				wantErrClass(t, env, "live column other than the source", lk.insert(t, env, src, lk.other(src), false), dialect.Constraint)
				wantErrClass(t, env, "live column on a dead row", lk.insert(t, env, src, src, true), dialect.Constraint)
				wantErrClass(t, env, "NULL live column on a live row", lk.insert(t, env, src, nil, false), dialect.Constraint)
				wantErrClass(t, env, "other live column on a dead row", lk.insert(t, env, src, lk.other(src), true), dialect.Constraint)
				// Nothing of the refused rows was stored.
				var n int
				col := map[string]string{"channels": "name", "credentials": "identity_id", "reg_tokens": "identity_id"}[lk.table]
				q := "SELECT count(*) FROM " + lk.table + " WHERE " + col + " = " + env.DB.Dialect().Placeholder(1) //nolint:gosec // fixed names and a dialect placeholder
				if err := env.DB.SQL().QueryRowContext(t.Context(), q, src).Scan(&n); err != nil || n != 0 {
					t.Errorf("%s holds %d rows of the refused source, %s; want 0", lk.table, n, safe(env.DB, err))
				}
			})
		}
	})
}

// TestSchema_ClosedSets: the schema's closed sets and ranges are refused by
// the database, and the two-column CHECKs (kind with secret_hash, kind with
// owner_id) hold.
func TestSchema_ClosedSets(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		p := d.Placeholder
		id := storetest.SeedIdentity(t, env, env.Unique("closed"), access.Agent, false)
		insert := func(q string, args ...any) error { return runtimeExec(t, env, q, args...) }

		// scopes.state
		for state, want := range map[string]dialect.Class{"open": ok, "done": ok, "retired": ok, "bogus": dialect.Constraint, "OPEN": dialect.Constraint} {
			q := "INSERT INTO scopes (name, state, created_at) VALUES (" + p(1) + ", " + p(2) + ", " + d.Now() + ")" //nolint:gosec // dialect text only; values are bound
			wantErrClass(t, env, "scope state "+state, insert(q, env.Unique("closedscope"), state), want)
		}
		t.Cleanup(func() {
			_ = insert("DELETE FROM enroll_tokens WHERE token_hash LIKE 'enr\\_%' ESCAPE '\\'")
			_ = insert("DELETE FROM scopes WHERE name LIKE 'closedscope\\_%' ESCAPE '\\'")
		})
		// enroll_tokens.uses_left
		for uses, want := range map[int]dialect.Class{0: ok, 1: ok, 1000: ok, 1001: dialect.Constraint, -1: dialect.Constraint} {
			q := "INSERT INTO enroll_tokens (token_hash, uses_left, expires_at, created_at, replaces) VALUES (" + p(1) + ", " + p(2) + ", " + //nolint:gosec // dialect text only; values are bound
				d.Now() + ", " + d.Now() + ", " + p(3) + ")"
			wantErrClass(t, env, "uses_left "+strconv.Itoa(uses), insert(q, env.Unique("enr"), uses, d.Bool(false)), want)
		}
		// credentials: secret_hash is set exactly when the kind is client_secret_basic.
		cred := "INSERT INTO credentials (identity_id, kind, secret_hash, created_at, revoked_at) VALUES (" + p(1) + ", " + p(2) + ", " + p(3) + ", " + //nolint:gosec // dialect text only; values are bound
			d.Now() + ", " + d.Now() + ")"
		wantErrClass(t, env, "client_secret_basic with a hash", insert(cred, id, "client_secret_basic", "h"), ok)
		wantErrClass(t, env, "client_secret_basic without a hash", insert(cred, id, "client_secret_basic", nil), dialect.Constraint)
		wantErrClass(t, env, "private_key_jwt without a hash", insert(cred, id, "private_key_jwt", nil), ok)
		wantErrClass(t, env, "private_key_jwt with a hash", insert(cred, id, "private_key_jwt", "h"), dialect.Constraint)
		wantErrClass(t, env, "unknown credential kind", insert(cred, id, "bogus", "h"), dialect.Constraint)
		t.Cleanup(func() { _ = insert("DELETE FROM credentials WHERE identity_id = "+p(1), id) }) //nolint:gosec // dialect placeholder; the id is bound

		// channels: owner_id is set exactly when the kind is inbox.
		ch := "INSERT INTO channels (name, live_name, kind, owner_id, created_at) VALUES (" + p(1) + ", " + p(1+1) + ", " + p(3) + ", " + p(4) + ", " + d.Now() + ")" //nolint:gosec // dialect text only; values are bound
		name := env.Unique("closedch")
		t.Cleanup(func() {
			_ = insert("DELETE FROM channels WHERE name IN ("+p(1)+", "+p(2)+", "+p(3)+", "+p(4)+")", name+"a", name+"b", name+"c", name+"d")
		}) //nolint:gosec // dialect placeholders; values are bound
		wantErrClass(t, env, "inbox with an owner", insert(ch, name+"a", name+"a", "inbox", id), ok)
		wantErrClass(t, env, "inbox without an owner", insert(ch, name+"b", name+"b", "inbox", nil), dialect.Constraint)
		wantErrClass(t, env, "chat with an owner", insert(ch, name+"c", name+"c", "chat", id), dialect.Constraint)
		wantErrClass(t, env, "chat without an owner", insert(ch, name+"d", name+"d", "chat", nil), ok)
		wantErrClass(t, env, "unknown channel kind", insert(ch, name+"e", name+"e", "bogus", nil), dialect.Constraint)
		wantErrClass(t, env, "a second inbox of one owner", insert(ch, name+"f", name+"f", "inbox", id), dialect.UniqueViolation)
	})
}

// TestSchema_TaskChecks: the database refuses a message whose content or task
// columns disagree with its type, two messages of one revision, a task or
// comment whose columns disagree with its form, an unknown map kind, and a
// reference of an unknown type, ordinal 0 or a taken ordinal. A reference's
// target need not exist (task-23).
func TestSchema_TaskChecks(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		p := d.Placeholder
		id := storetest.SeedIdentity(t, env, env.Unique("taskck"), access.Agent, false)
		name := env.Unique("taskckch")
		channel, err := d.InsertReturningID(t.Context(), env.DB.SQL(),
			"INSERT INTO channels (name, live_name, kind, created_at) VALUES ("+p(1)+", "+p(2)+", 'tasks', "+d.Now()+")", name, name) //nolint:gosec // dialect text only; values are bound
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		t.Cleanup(func() {
			mine := " WHERE task_id IN (SELECT id FROM tasks WHERE channel_id = " + p(1) + ")"
			for _, q := range []string{
				"DELETE FROM messages WHERE channel_id = " + p(1),
				"DELETE FROM task_revision_refs" + mine,
				"DELETE FROM task_revision_maps" + mine,
				"DELETE FROM task_revisions" + mine,
				"DELETE FROM tasks WHERE channel_id = " + p(1) + " AND parent_id IS NOT NULL",
				"DELETE FROM tasks WHERE channel_id = " + p(1),
				"DELETE FROM channels WHERE id = " + p(1),
			} {
				if err := runtimeExec(t, env, q, channel); err != nil {
					t.Errorf("cleanup: %s", safe(env.DB, err))
				}
			}
		})

		// tasks: one row per task or comment.
		ins := "INSERT INTO tasks (channel_id, revision, is_comment, parent_id, rank_key, status, owner_id, priority, deferred, search_id, deferred_until, leased_until) VALUES (" + //nolint:gosec // dialect text only; values are bound
			p(1) + ", 1, " + p(2) + ", " + p(3) + ", " + p(4) + ", " + p(5) + ", " + p(6) + ", " + p(7) + ", " + p(8) + ", " + p(9) + ", "
		var parent int64
		parent, err = d.InsertReturningID(t.Context(), env.DB.SQL(), ins+"NULL, NULL)", channel, d.Bool(false), nil, "a", "pending", nil, 0, d.Bool(false), fixture.NewSearchRow(t, env))
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		task := func(what string, want dialect.Class, comment bool, parent, rank, status, owner, priority any, leased bool) {
			t.Helper()
			lease := "NULL, NULL)"
			if leased {
				lease = "NULL, " + d.Now() + ")"
			}
			wantErrClass(t, env, what, runtimeExec(t, env, ins+lease, channel, d.Bool(comment), parent, rank, status, owner, priority, d.Bool(false), fixture.NewSearchRow(t, env)), want)
		}
		deferral := func(what string, want dialect.Class, comment bool, parent, rank, status, owner any, indefinite, byTime bool) {
			t.Helper()
			until := "NULL, NULL)"
			if byTime {
				until = d.Now() + ", NULL)"
			}
			wantErrClass(t, env, what, runtimeExec(t, env, ins+until, channel, d.Bool(comment), parent, rank, status, owner, nil, d.Bool(indefinite), fixture.NewSearchRow(t, env)), want)
		}
		task("in_progress without an owner", dialect.Constraint, false, nil, "a", "in_progress", nil, nil, false)
		task("in_progress with an owner and a lease", ok, false, nil, "a", "in_progress", id, 4, true)
		task("lease on a pending task", dialect.Constraint, false, nil, "a", "pending", id, nil, true)
		task("unknown status", dialect.Constraint, false, nil, "a", "bogus", nil, nil, false)
		task("priority 5", dialect.Constraint, false, nil, "a", "pending", nil, 5, false)
		task("comment with a status", dialect.Constraint, true, parent, nil, "pending", nil, nil, false)
		task("comment", ok, true, parent, nil, nil, nil, nil, false)
		task("task without a rank", dialect.Constraint, false, nil, nil, "pending", nil, nil, false)
		deferral("indefinite deferral of a pending task", ok, false, nil, "a", "pending", nil, true, false)
		deferral("timed deferral of a pending task", ok, false, nil, "a", "pending", id, false, true)
		deferral("both forms", dialect.Constraint, false, nil, "a", "pending", nil, true, true)
		deferral("indefinite deferral in progress", dialect.Constraint, false, nil, "a", "in_progress", id, true, false)
		deferral("timed deferral in progress", dialect.Constraint, false, nil, "a", "in_progress", id, false, true)
		deferral("indefinitely deferred comment", dialect.Constraint, true, parent, nil, nil, nil, true, false)
		deferral("comment deferred by time", dialect.Constraint, true, parent, nil, nil, nil, false, true)

		// task_revisions and task_revision_maps.
		rev := "INSERT INTO task_revisions (task_id, revision, subject, size_bytes, deferred) VALUES (" + p(1) + ", 1, 's', 1, " + p(2) + ")" //nolint:gosec // dialect text only; values are bound
		wantErrClass(t, env, "revision", runtimeExec(t, env, rev, parent, d.Bool(false)), ok)
		kv := "INSERT INTO task_revision_maps (task_id, revision, map_kind, map_key, map_value) VALUES (" + p(1) + ", 1, " + p(2) + ", 'k', 'v')" //nolint:gosec // dialect text only; values are bound
		wantErrClass(t, env, "metadata entry", runtimeExec(t, env, kv, parent, "metadata"), ok)
		wantErrClass(t, env, "context entry", runtimeExec(t, env, kv, parent, "context"), ok)
		wantErrClass(t, env, "unknown map kind", runtimeExec(t, env, kv, parent, "bogus"), dialect.Constraint)
		ref := "INSERT INTO task_revision_refs (task_id, revision, ordinal, ref_type, target_id) VALUES (" + p(1) + ", 1, " + p(2) + ", " + p(3) + ", " + p(4) + ")" //nolint:gosec // dialect text only; values are bound
		// No task has this id.
		const nothing = int64(9007199254740991)
		wantErrClass(t, env, "reference", runtimeExec(t, env, ref, parent, 1, "blocked_by", parent), ok)
		wantErrClass(t, env, "reference to no task", runtimeExec(t, env, ref, parent, 2, "relates_to", nothing), ok)
		wantErrClass(t, env, "unknown reference type", runtimeExec(t, env, ref, parent, 3, "bogus", parent), dialect.Constraint)
		wantErrClass(t, env, "reference ordinal 0", runtimeExec(t, env, ref, parent, 0, "duplicates", parent), dialect.Constraint)
		wantErrClass(t, env, "a second reference of one ordinal", runtimeExec(t, env, ref, parent, 1, "supersedes", nothing), dialect.UniqueViolation)

		// messages: content exactly on an unredacted chat message, the task
		// columns exactly on a task message, one message per revision.
		msg := "INSERT INTO messages (seq, channel_id, sender_id, sender_kind, created_at, msg_type, content, task_id, task_revision, thread_root, redacted, size_bytes) VALUES (" + //nolint:gosec // dialect text only; values are bound
			p(1) + ", " + p(2) + ", " + p(3) + ", 'agent', " + d.Now() + ", " + p(4) + ", " + p(5) + ", " + p(6) + ", " + p(7) + ", " + p(8) + ", " + p(9) + ", 1)"
		seq := time.Now().UnixMicro() // within NUMBER(16); unique enough for one test
		message := func(what string, want dialect.Class, typ string, content, taskID, revision any, redacted bool) {
			t.Helper()
			seq++
			wantErrClass(t, env, what, runtimeExec(t, env, msg, seq, channel, id, typ, content, taskID, revision, seq, d.Bool(redacted)), want)
		}
		message("chat without content", dialect.Constraint, "chat", nil, nil, nil, false)
		message("chat with content", ok, "chat", "c", nil, nil, false)
		message("redacted chat with content", dialect.Constraint, "chat", "c", nil, nil, true)
		message("redacted chat without content", ok, "chat", nil, nil, nil, true)
		message("task message with content", dialect.Constraint, "task", "c", parent, 1, false)
		message("task message without task_id", dialect.Constraint, "task", nil, nil, 1, false)
		message("task message without task_revision", dialect.Constraint, "task", nil, parent, nil, false)
		message("task message", ok, "task", nil, parent, 1, false)
		message("chat with task_id", dialect.Constraint, "chat", "c", parent, nil, false)
		named := "INSERT INTO messages (seq, channel_id, sender_id, sender_kind, created_at, msg_type, content, task_id, task_revision, thread_root, redacted, size_bytes, search_id) VALUES (" + //nolint:gosec // dialect text only; values are bound
			p(1) + ", " + p(2) + ", " + p(3) + ", 'agent', " + d.Now() + ", " + p(4) + ", " + p(5) + ", " + p(6) + ", " + p(7) + ", " + p(8) + ", " + p(9) + ", 1, " + p(10) + ")"
		row := fixture.NewSearchRow(t, env)
		search := func(what string, want dialect.Class, typ string, content, taskID, revision any, redacted bool) {
			t.Helper()
			seq++
			wantErrClass(t, env, what, runtimeExec(t, env, named, seq, channel, id, typ, content, taskID, revision, seq, d.Bool(redacted), row), want)
		}
		search("task message with a search row", dialect.Constraint, "task", nil, parent, 3, false)
		search("redacted chat with a search row", dialect.Constraint, "chat", nil, nil, nil, true)
		search("chat with a search row", ok, "chat", "c", nil, nil, false)
		search("a second item of one search row", dialect.UniqueViolation, "chat", "c", nil, nil, false)
		message("second message of one revision", dialect.UniqueViolation, "task", nil, parent, 1, false)
		message("message of the next revision", ok, "task", nil, parent, 2, false)
	})
}

// TestSchema_MemoryChecks: the database refuses a message whose memory columns
// disagree with its type, two messages of one revision, and a revision of no
// memory.
func TestSchema_MemoryChecks(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		p := d.Placeholder
		id := storetest.SeedIdentity(t, env, env.Unique("memck"), access.Agent, false)
		name := env.Unique("memckch")
		channel, err := d.InsertReturningID(t.Context(), env.DB.SQL(),
			"INSERT INTO channels (name, live_name, kind, created_at) VALUES ("+p(1)+", "+p(2)+", 'memory', "+d.Now()+")", name, name) //nolint:gosec // dialect text only; values are bound
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		t.Cleanup(func() {
			for _, q := range []string{
				"DELETE FROM messages WHERE channel_id = " + p(1),
				"DELETE FROM memory_revisions WHERE memory_id IN (SELECT id FROM memories WHERE channel_id = " + p(1) + ")",
				"DELETE FROM memories WHERE channel_id = " + p(1),
				"DELETE FROM channels WHERE id = " + p(1),
			} {
				if err := runtimeExec(t, env, q, channel); err != nil {
					t.Errorf("cleanup: %s", safe(env.DB, err))
				}
			}
		})
		memory, err := d.InsertReturningID(t.Context(), env.DB.SQL(),
			"INSERT INTO memories (channel_id, revision, accessed_at, search_id, pruned, served_count, used_count, grace_served, grace_start) VALUES ("+p(1)+", 1, "+d.Now()+", "+p(2)+", "+p(3)+", 0, 0, 0, "+d.Now()+")", channel, fixture.NewSearchRow(t, env), d.Bool(false)) //nolint:gosec // dialect text only; values are bound
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		rev := "INSERT INTO memory_revisions (memory_id, revision, content, size_bytes) VALUES (" + p(1) + ", 1, 'c', 1)" //nolint:gosec // dialect text only; values are bound
		wantErrClass(t, env, "revision", runtimeExec(t, env, rev, memory), ok)
		// No memory has this id.
		wantErrClass(t, env, "revision of no memory", runtimeExec(t, env, rev, int64(9007199254740991)), dialect.Constraint)

		msg := "INSERT INTO messages (seq, channel_id, sender_id, sender_kind, created_at, msg_type, content, memory_id, memory_revision, thread_root, redacted, size_bytes) VALUES (" + //nolint:gosec // dialect text only; values are bound
			p(1) + ", " + p(2) + ", " + p(3) + ", 'agent', " + d.Now() + ", " + p(4) + ", " + p(5) + ", " + p(6) + ", " + p(7) + ", " + p(8) + ", " + p(9) + ", 1)"
		seq := time.Now().UnixMicro() // within NUMBER(16); unique enough for one test
		message := func(what string, want dialect.Class, typ string, content, memoryID, revision any) {
			t.Helper()
			seq++
			wantErrClass(t, env, what, runtimeExec(t, env, msg, seq, channel, id, typ, content, memoryID, revision, seq, d.Bool(false)), want)
		}
		message("memory message without memory_id", dialect.Constraint, "memory", nil, nil, 1)
		message("memory message without memory_revision", dialect.Constraint, "memory", nil, memory, nil)
		message("chat with memory_id", dialect.Constraint, "chat", "c", memory, nil)
		message("memory message", ok, "memory", nil, memory, 1)
		message("second message of one revision", dialect.UniqueViolation, "memory", nil, memory, 1)
		message("message of the next revision", ok, "memory", nil, memory, 2)
	})
}

// TestSchema_NoCascades: no foreign key of the schema deletes or nulls its
// children (the delete rules are NO ACTION).
func TestSchema_NoCascades(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := productOwner(t, env)
		var q string
		var args []any
		switch env.Engine {
		case dialect.Postgres:
			q = `SELECT con.conname FROM pg_constraint con JOIN pg_class c ON c.oid = con.conrelid
				JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = $1 AND con.contype = 'f' AND (con.confdeltype <> 'a' OR con.confupdtype <> 'a')`
			args = []any{x.Name}
		case dialect.Oracle:
			q = `SELECT LOWER(constraint_name) FROM user_constraints WHERE constraint_type = 'R' AND delete_rule <> 'NO ACTION'`
		}
		rows, err := x.Owner.QueryContext(t.Context(), q, args...)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = rows.Close() }()
		var bad []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(safe(env.DB, err))
			}
			bad = append(bad, n)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(safe(env.DB, err))
		}
		if len(bad) > 0 {
			t.Fatalf("foreign keys with a delete or update action: %s", strings.Join(bad, ", "))
		}
	})
}

// TestSchema_EveryTableGranted: the runtime user reads every product table,
// and none of the applier's bookkeeping tables but schema_version.
func TestSchema_EveryTableGranted(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		x := productOwner(t, env)
		s, err := catalogOf(env, x).Snapshot(t.Context(), x.Owner)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		n := 0
		for _, tb := range applied(s).Tables {
			if strings.HasPrefix(tb.Name, "schema_") {
				continue
			}
			n++
			var c int
			err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM "+tb.Name).Scan(&c) //nolint:gosec // a table name from the catalog
			if err != nil {
				t.Errorf("runtime SELECT on %s: %s", tb.Name, safe(env.DB, err))
			}
		}
		if n != 35 {
			t.Errorf("%d product tables, want 35", n)
		}
	})
}
