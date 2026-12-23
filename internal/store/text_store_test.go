//go:build store

package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// textAtBound is 65536 bytes: 21843 three-byte characters, one four-byte
// character, a line break and two ASCII bytes.
func textAtBound(t *testing.T) string {
	t.Helper()
	s := strings.Repeat("€", 21843) + "😀" + "\n" + "ab"
	if len(s) != store.MaxTextBytes {
		t.Fatalf("the test value is %d bytes, want %d", len(s), store.MaxTextBytes)
	}
	return s
}

// TestText_RoundTrip is the go-ora proof: a text column takes and returns,
// byte for byte, the largest value, bound through Dialect.Text on the
// runtime pool. The scratch table is the type mapping's text column, made by
// the owner (the product schema's tables are not needed).
func TestText_RoundTrip(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		d := env.DB.Dialect()
		p := d.Placeholder
		var create, grant string
		switch env.Engine {
		case dialect.Postgres:
			create = `CREATE TABLE text_probe (
				id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991) CONSTRAINT text_probe_pk PRIMARY KEY,
				body text COLLATE "C" NOT NULL CONSTRAINT text_probe_body_len CHECK (octet_length(body) <= 65536),
				note text COLLATE "C" CONSTRAINT text_probe_note_len CHECK (octet_length(note) <= 65536))`
			grant = `GRANT SELECT, INSERT, UPDATE, DELETE ON text_probe TO "` + env.RuntimeRole + `"`
		case dialect.Oracle:
			create = `CREATE TABLE text_probe (
				id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991) CONSTRAINT text_probe_pk PRIMARY KEY,
				body CLOB NOT NULL,
				note CLOB)`
			grant = `GRANT SELECT, INSERT, UPDATE, DELETE ON text_probe TO "` + strings.ToUpper(env.RuntimeRole) + `"`
		}
		ctx := t.Context()
		for _, st := range []string{create, grant} {
			if _, err := env.Owner.ExecContext(ctx, st); err != nil {
				t.Fatalf("scratch table: %s", safe(env.DB, err))
			}
		}
		t.Cleanup(func() {
			drop := "DROP TABLE text_probe"
			if env.Engine == dialect.Oracle {
				drop += " PURGE"
			}
			_, _ = env.Owner.ExecContext(context.WithoutCancel(t.Context()), drop) // t.Context() is canceled before cleanups run
		})

		want := textAtBound(t)
		if err := store.CheckText(want); err != nil {
			t.Fatal(err)
		}
		ins := "INSERT INTO text_probe (body, note) VALUES (" + p(1) + ", " + p(2) + ")" //nolint:gosec // dialect placeholders; values are bound
		const small = "line one\r\nline two \U0001F600"
		for _, v := range [][2]string{{want, want}, {small, ""}} {
			if _, err := env.DB.SQL().ExecContext(ctx, ins, d.Text(v[0]), d.Text(v[1])); err != nil {
				t.Fatalf("insert %d bytes: %s", len(v[0]), safe(env.DB, err))
			}
		}
		rows, err := env.DB.SQL().QueryContext(ctx, "SELECT body, note FROM text_probe ORDER BY id")
		if err != nil {
			t.Fatalf("read back: %s", safe(env.DB, err))
		}
		defer func() { _ = rows.Close() }()
		var bodies []string
		var notes []*string
		for rows.Next() {
			var body string
			var note *string
			if err := rows.Scan(&body, &note); err != nil {
				t.Fatalf("scan: %s", safe(env.DB, err))
			}
			bodies, notes = append(bodies, body), append(notes, note)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read back: %s", safe(env.DB, err))
		}
		if len(bodies) != 2 {
			t.Fatalf("%d rows, want 2", len(bodies))
		}
		if bodies[0] != want || notes[0] == nil || *notes[0] != want {
			t.Fatalf("round trip changed the 65536-byte value (body %d bytes)", len(bodies[0]))
		}
		if bodies[1] != small || notes[1] != nil {
			t.Fatalf("small value: body %q note %v, want %q and NULL", bodies[1], notes[1], small)
		}
	})
}

// TestSchema_TextByteCheck: Postgres refuses 65537 bytes in messages.content
// itself, as a constraint violation. Oracle skips: its CLOB has no byte
// bound (LENGTHB does not apply to a multi-byte CLOB), so store.CheckText is
// the bound there (TestText_GoBound).
func TestSchema_TextByteCheck(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Postgres {
			t.Skip("Postgres only: an Oracle CLOB has no byte bound; store.CheckText enforces it (TestText_GoBound)")
		}
		sender := storetest.SeedIdentity(t, env, env.Unique("textchk"), access.Agent, false)
		channel := insertChannel(t, env, env.Unique("textchk"))
		for _, c := range []struct {
			name string
			n    int
			ok   bool
		}{{"65536 bytes", 65536, true}, {"65537 bytes", 65537, false}} {
			err := insertMessage(t, env, channel, sender, strings.Repeat("a", c.n))
			switch {
			case c.ok && err != nil:
				t.Errorf("%s: %s", c.name, safe(env.DB, err))
			case !c.ok && err == nil:
				t.Errorf("%s were stored", c.name)
			case !c.ok && env.DB.Class(err) != dialect.Constraint:
				t.Errorf("%s: class %v, want Constraint (%s)", c.name, env.DB.Class(err), safe(env.DB, err))
			}
		}
	})
}

// insertChannel inserts a live chat channel as the runtime user and removes
// it with its messages when the test ends.
func insertChannel(t *testing.T, env *storetest.Env, name string) int64 {
	t.Helper()
	d := env.DB.Dialect()
	p := d.Placeholder
	ins := "INSERT INTO channels (name, live_name, kind, created_at) VALUES (" + p(1) + ", " + p(2) + ", 'chat', " + d.Now() + ")" //nolint:gosec // dialect text only; values are bound
	id, err := d.InsertReturningID(t.Context(), env.DB.SQL(), ins, name, name)
	if err != nil {
		t.Fatalf("insert channel: %s", safe(env.DB, err))
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())                                                 // t.Context() is canceled before cleanups run
		_, _ = env.DB.SQL().ExecContext(ctx, "DELETE FROM messages WHERE channel_id = "+p(1), id) //nolint:gosec // dialect placeholder; the id is bound
		_, _ = env.DB.SQL().ExecContext(ctx, "DELETE FROM channels WHERE id = "+p(1), id)         //nolint:gosec // dialect placeholder; the id is bound
	})
	return id
}

// insertMessage inserts a chat message with the given content as the runtime user.
func insertMessage(t *testing.T, env *storetest.Env, channel, sender int64, content string) error {
	t.Helper()
	d := env.DB.Dialect()
	p := d.Placeholder
	seq := time.Now().UnixMicro()                                                                                                                        // within NUMBER(16); unique enough for one test
	ins := "INSERT INTO messages (seq, channel_id, sender_id, sender_kind, created_at, msg_type, content, thread_root, redacted, size_bytes) VALUES (" + //nolint:gosec // dialect text only; values are bound
		p(1) + ", " + p(2) + ", " + p(3) + ", 'agent', " + d.Now() + ", 'chat', " + p(4) + ", " + p(5) + ", " + p(6) + ", " + p(7) + ")"
	_, err := env.DB.SQL().ExecContext(t.Context(), ins, seq, channel, sender, d.Text(content), seq, d.Bool(false), len(content))
	return err
}
