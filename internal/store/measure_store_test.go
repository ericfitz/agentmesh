//go:build store

package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// measureWaitMax bounds every wait of the probe.
const measureWaitMax = 60 * time.Second

var descriptionStart = regexp.MustCompile(`(?i)\(\s*description\s*=`)

// TestMeasure_AbortReleasesLock measures how long after a session is cut off
// another session can lock a row the first one held (Task C.12, Step 1). It
// skips unless AGENTMESH_MEASURE=1, so the gate never runs it. Cases:
//
//	a: the sockets freeze (a silent peer), then the call's context ends and
//	   the store aborts the session after AbortGrace;
//	b: the client closes the sockets cleanly (no logoff reaches the server);
//	c-client-expire: as a, with EXPIRE_TIME=1 (minutes) put in the connect
//	   descriptor. That makes the client probe an idle connection; it cannot
//	   make the server notice a dead client, so it measures only what the
//	   client-side setting changes. Freezer.Close sends a FIN, so no case
//	   models a peer that sends nothing at all.
//
// Each case logs one line: measure: case=<a|b|c-client-expire> engine=<e> lock_free_after_ms=<n>.
// The time runs from the moment the client's sockets are closed (case a: when
// the aborted call returned) until a FOR UPDATE NOWAIT on the row succeeds,
// polled every 250 ms for at most 60 seconds ("lock_free_after_ms=>60000").
func TestMeasure_AbortReleasesLock(t *testing.T) {
	if os.Getenv("AGENTMESH_MEASURE") != "1" {
		t.Skip("set AGENTMESH_MEASURE=1 to run the abort measurement")
	}
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		for _, c := range []string{"a", "b", "c-client-expire"} {
			t.Run(c, func(t *testing.T) { measureCase(t, env, c) })
		}
	})
}

func measureCase(t *testing.T, env *storetest.Env, which string) {
	cfg := env.Config
	cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
	if which == "c-client-expire" {
		if env.Engine != dialect.Oracle {
			t.Skip("measure: case=c-client-expire needs an Oracle connect descriptor")
		}
		if strings.Contains(strings.ToUpper(cfg.Connect), "EXPIRE_TIME") {
			t.Skip("measure: case=c-client-expire skipped: the connect string already sets EXPIRE_TIME, so the case would not measure what it names")
		}
		loc := descriptionStart.FindStringIndex(cfg.Connect)
		if loc == nil {
			t.Skip("measure: case=c-client-expire skipped: the connect string is not a descriptor, so EXPIRE_TIME cannot be added to it")
		}
		cfg.Connect = cfg.Connect[:loc[1]] + "(EXPIRE_TIME=1)" + cfg.Connect[loc[1]:]
	}
	p := env.DB.Dialect().Placeholder
	name := fmt.Sprintf("measure-%s-%d", which, time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(t.Context(), 3*measureWaitMax)
	defer cancel()
	if _, err := env.DB.SQL().ExecContext(ctx, "INSERT INTO probe (name) VALUES ("+p(1)+")", name); err != nil {
		t.Fatal(safe(env.DB, err))
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(t.Context()), 20*time.Second)
		defer ccancel()
		if _, err := env.DB.SQL().ExecContext(cctx, "DELETE FROM probe WHERE name = "+p(1), name); err != nil {
			t.Logf("measure: cleanup of the probe row failed: %s", safe(env.DB, err))
		}
	})

	var fz storetest.Freezer
	victim, err := store.OpenForTest(ctx, cfg, fz.Wrap)
	if err != nil {
		if which == "c-client-expire" {
			t.Skipf("measure: case=c-client-expire skipped: the driver refused the descriptor with EXPIRE_TIME: %s", safe(env.DB, err))
		}
		t.Fatal(safe(env.DB, err))
	}
	defer func() { _ = victim.Close() }()
	conn, err := victim.SQL().Conn(ctx)
	if err != nil {
		t.Fatal(safe(victim, err))
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(safe(victim, err))
	}
	//nolint:gosec // G202: only a placeholder written in code is concatenated, never input
	if _, err := tx.ExecContext(ctx, "UPDATE probe SET name = name WHERE name = "+p(1), name); err != nil {
		t.Fatal(safe(victim, err))
	}

	var cut time.Time
	if which == "b" {
		abort, err := store.SessionAbort(conn)
		if err != nil {
			t.Fatal(safe(victim, err))
		}
		cut = time.Now()
		abort()
	} else {
		fz.Freeze()
		qctx, qcancel := context.WithTimeout(ctx, time.Second)
		probe := "SELECT 1"
		if env.Engine == dialect.Oracle {
			probe += " FROM dual"
		}
		_, err := tx.ExecContext(qctx, probe)
		qcancel()
		cut = time.Now()
		if err == nil {
			t.Fatal("a call on a frozen session succeeded")
		}
		fz.Thaw()
	}
	_ = tx.Rollback() // the session is gone; this only releases database/sql's side

	freed := time.Duration(-1)
	for time.Since(cut) < measureWaitMax {
		if tryLock(ctx, env, name) == nil {
			freed = time.Since(cut)
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if freed < 0 {
		t.Logf("measure: case=%s engine=%s lock_free_after_ms=>%d", which, env.Engine, measureWaitMax.Milliseconds())
		return
	}
	t.Logf("measure: case=%s engine=%s lock_free_after_ms=%d", which, env.Engine, freed.Milliseconds())
}

// tryLock takes the row's lock without waiting from another session, and
// releases it.
func tryLock(ctx context.Context, env *storetest.Env, name string) error {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := env.DB.SQL().BeginTx(cctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var n sql.NullString
	return tx.QueryRowContext(cctx, "SELECT name FROM probe WHERE name = "+env.DB.Dialect().Placeholder(1)+" FOR UPDATE NOWAIT", name).Scan(&n)
}
