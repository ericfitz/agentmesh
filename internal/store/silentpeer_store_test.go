//go:build store

package store_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// The silent-peer tests freeze the sockets of a pool of their own and never
// run in parallel with another test that dials.

// within runs fn and fails the test, leaving fn behind, if it has not returned
// within limit: a call the abort does not end then fails cleanly instead of
// hanging until the package timeout.
func within(t *testing.T, limit time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(limit):
		storetest.DumpGoroutines(t)
		t.Fatalf("%s did not return within %v", what, limit)
	}
}

// probeSession is a value that differs between two sessions of the database.
func probeSession(ctx context.Context, env *storetest.Env, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (string, error) {
	q := "SELECT pg_backend_pid()::text"
	if env.Engine == dialect.Oracle {
		q = "SELECT sys_context('USERENV', 'SESSIONID') FROM dual"
	}
	var id string
	err := db.QueryRowContext(ctx, q).Scan(&id)
	return id, err
}

// frozenPool opens a pool of one connection whose sockets freeze with fz.
func frozenPool(t *testing.T, env *storetest.Env, fz *storetest.Freezer) *store.DB {
	t.Helper()
	cfg := env.Config
	cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
	db, err := store.OpenForTest(t.Context(), cfg, fz.Wrap)
	if err != nil {
		t.Fatal(safe(env.DB, err))
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestStore_ReadEndsOnSilentPeer: with the runtime pool's sockets frozen
// during a query, a call under a 1-second context returns within 1 second plus
// AbortGrace plus one second, with a LostConnection class on Oracle; after
// the thaw the next call on the pool succeeds on a new session.
func TestStore_ReadEndsOnSilentPeer(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		const grace = 200 * time.Millisecond
		defer store.SetGuardGraceForTest(grace)()
		var fz storetest.Freezer
		db := frozenPool(t, env, &fz)
		before, err := probeSession(t.Context(), env, db.SQL())
		if err != nil {
			t.Fatal(safe(db, err))
		}
		fz.Freeze()
		const qBound = 200 * time.Millisecond
		qctx, cancel := context.WithTimeout(t.Context(), qBound)
		defer cancel()
		begun := time.Now()
		within(t, 30*time.Second, "the call on a frozen session", func() { _, err = probeSession(qctx, env, db.SQL()) })
		elapsed := time.Since(begun)
		if err == nil {
			t.Fatal("a query on a frozen session succeeded")
		}
		if limit := qBound + grace + time.Second; elapsed > limit {
			t.Errorf("the call returned after %v, want within %v", elapsed, limit)
		}
		if c := db.Class(err); env.Engine == dialect.Oracle && c != dialect.LostConnection {
			t.Errorf("class %s, want LostConnection on Oracle", c)
		}
		t.Logf("the frozen call returned after %v: class %s", elapsed, db.Class(err))
		fz.Thaw()
		after, err := probeSession(t.Context(), env, db.SQL())
		if err != nil {
			t.Fatalf("the next call after the thaw: %s", safe(db, err))
		}
		if after == before {
			t.Errorf("the next call ran on session %s again, want a new session", after)
		}
	})
}

// TestOpen_PingOnSilentPeer: with the sockets frozen after the handshake,
// store.Open returns an error within its ping bound plus AbortGrace plus one
// second.
func TestOpen_PingOnSilentPeer(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		bound := 500 * time.Millisecond
		if env.Engine == dialect.Oracle {
			bound = 2 * time.Second
		}
		const grace = 200 * time.Millisecond
		defer store.SetGuardGraceForTest(grace)()
		defer store.SetConnectTimeoutForTest(bound)()
		var fz storetest.Freezer
		defer store.SetConnectedHookForTest(fz.Freeze)()
		begun := time.Now()
		var db *store.DB
		var err error
		within(t, bound+30*time.Second, "Open over a frozen session", func() { db, err = store.OpenForTest(t.Context(), env.Config, fz.Wrap) })
		elapsed := time.Since(begun)
		if err == nil {
			_ = db.Close()
			t.Fatal("Open succeeded over a frozen session")
		}
		if limit := bound + grace + time.Second; elapsed > limit {
			t.Errorf("Open returned after %v, want within %v", elapsed, limit)
		}
		t.Logf("Open on a frozen session returned after %v", elapsed)
	})
}

// TestStore_AbortOnce: aborting a session twice closes it once (on Oracle; a
// Postgres session has nothing to close); a call that ended in time arms
// nothing, and its session goes back to the pool.
func TestStore_AbortOnce(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		cfg := env.Config
		cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
		db, err := store.Open(t.Context(), cfg)
		if err != nil {
			t.Fatal(safe(env.DB, err))
		}
		defer func() { _ = db.Close() }()

		// A call that ended in time: its context ends only afterwards.
		const grace = 100 * time.Millisecond
		defer store.SetGuardGraceForTest(grace)()
		cctx, cancel := context.WithCancel(t.Context())
		first, err := probeSession(cctx, env, db.SQL())
		if err != nil {
			t.Fatal(safe(db, err))
		}
		cancel()
		time.Sleep(grace + 100*time.Millisecond)
		again, err := probeSession(t.Context(), env, db.SQL())
		if err != nil {
			t.Fatalf("the session was closed after its call ended in time: %s", safe(db, err))
		}
		if again != first {
			t.Errorf("the session changed from %s to %s: a call that ended in time discarded it", first, again)
		}

		conn, err := db.SQL().Conn(t.Context())
		if err != nil {
			t.Fatal(safe(db, err))
		}
		defer func() { _ = conn.Close() }()
		abort, err := store.SessionAbort(conn)
		if err != nil {
			t.Fatal(safe(db, err))
		}
		one, two := abort(), abort()
		wantOne := env.Engine == dialect.Oracle
		if one != wantOne || two {
			t.Errorf("abort twice reported %v then %v, want %v then false", one, two, wantOne)
		}
		if wantOne {
			if _, err := probeSession(t.Context(), env, conn); err == nil {
				t.Error("a call on an aborted session succeeded")
			}
		}
	})
}
