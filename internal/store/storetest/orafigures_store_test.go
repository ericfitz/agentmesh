//go:build store

package storetest

import (
	"context"
	"database/sql"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// measureSeconds reads AGENTMESH_TEST_MEASURE_SECONDS: the figures below run
// only when it is set (to a number of seconds from 1 to 3600), by hand, for
// docs/test-databases.md.
func measureSeconds(t *testing.T) int {
	t.Helper()
	v := os.Getenv("AGENTMESH_TEST_MEASURE_SECONDS")
	if v == "" {
		t.Skip("AGENTMESH_TEST_MEASURE_SECONDS is not set")
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 3600 {
		t.Fatalf("AGENTMESH_TEST_MEASURE_SECONDS is %q, want 1 to 3600", v)
	}
	return n
}

// TestOra_MeasureSessions samples, every 200 ms for the given seconds, the
// GV$SESSION rows of every amtest_ user and of the test admin, other than
// this run's own users and this process's admin sessions, and logs the peak.
// Start it, then start the suites to measure.
func TestOra_MeasureSessions(t *testing.T) {
	secs := measureSeconds(t)
	EachEngine(t, func(t *testing.T, env *Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only")
		}
		ctx := t.Context()
		a := env.NewAdmin(t)
		if err := a.CheckIdentity(ctx); err != nil {
			t.Fatal(DescribeError("measure", err))
		}
		p := pinnedOf(t, a)
		ownPat := strings.ReplaceAll(strings.ToUpper(NamePrefix+env.RunID+"_"), "_", `\_`) + "%"
		// This process's admin sessions (the harness's and this one) are
		// excluded by their SIDs, read now.
		var mine []string
		for _, x := range []Admin{env.Admin(), a} {
			xp := pinnedOf(t, x)
			var sid string
			if err := xp.conn.QueryRowContext(ctx, "SELECT SYS_CONTEXT('USERENV','SID') || ',' || SYS_CONTEXT('USERENV','INSTANCE') FROM dual").Scan(&sid); err != nil {
				t.Fatal(DescribeError("measure", err))
			}
			mine = append(mine, sid)
		}
		params, err := parameters(ctx, p.conn)
		if err != nil {
			t.Logf("v$parameter: %v", DescribeError("v$parameter", err))
		}
		t.Logf("parameters: %v", params)
		q := `SELECT username, sid || ',' || inst_id FROM gv$session
			WHERE (username = 'AM_TEST_ADMIN' OR username LIKE 'AMTEST\_%' ESCAPE '\')
			AND username NOT LIKE :1 ESCAPE '\'`
		peak, peakAdmin, peakUsers := 0, 0, map[string]int{}
		end := time.Now().Add(time.Duration(secs) * time.Second)
		for time.Now().Before(end) {
			n, nAdmin, users, err := sampleSessions(ctx, p.conn, q, ownPat, mine)
			if err != nil {
				t.Fatal(DescribeError("measure", err))
			}
			if n > peak {
				peak, peakAdmin, peakUsers = n, nAdmin, users
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(200 * time.Millisecond):
			}
		}
		t.Logf("peak sessions: %d (am_test_admin %d); by user at the peak: %v", peak, peakAdmin, peakUsers)
	})
}

// TestOra_Figures logs the time of a new connection (dial, mTLS, login and
// session setup) and the round trip of a one-row primary-key SELECT on probe.
func TestOra_Figures(t *testing.T) {
	measureSeconds(t)
	EachEngine(t, func(t *testing.T, env *Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only")
		}
		ctx := t.Context()
		var conns []time.Duration
		for range 5 {
			start := time.Now()
			db, err := store.Open(ctx, env.Config)
			if err != nil {
				t.Fatal(DescribeError("measure", err))
			}
			conns = append(conns, time.Since(start))
			_ = db.Close()
		}
		var id int64
		if _, err := env.DB.SQL().ExecContext(ctx, "INSERT INTO probe (name) VALUES (:1) RETURNING id INTO :2",
			env.Unique("fig"), sql.Out{Dest: &id}); err != nil {
			t.Fatal(DescribeError("measure", err))
		}
		c, err := env.DB.SQL().Conn(ctx)
		if err != nil {
			t.Fatal(DescribeError("measure", err))
		}
		defer func() { _ = c.Close() }()
		var rts []time.Duration
		for range 20 {
			var name string
			start := time.Now()
			if err := c.QueryRowContext(ctx, "SELECT name FROM probe WHERE id = :1", id).Scan(&name); err != nil {
				t.Fatal(DescribeError("measure", err))
			}
			rts = append(rts, time.Since(start))
		}
		slices.Sort(conns)
		slices.Sort(rts)
		t.Logf("new connection (store.Open with its ping): min %v median %v max %v", conns[0], conns[len(conns)/2], conns[len(conns)-1])
		t.Logf("primary-key SELECT round trip: min %v median %v max %v", rts[0], rts[len(rts)/2], rts[len(rts)-1])
	})
}

// parameters reads the sessions and processes parameters.
func parameters(ctx context.Context, c *sql.Conn) ([]string, error) {
	rows, err := c.QueryContext(ctx, "SELECT name || '=' || value FROM v$parameter WHERE name IN ('sessions', 'processes') ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// sampleSessions counts the rows of q, other than the sessions in mine.
func sampleSessions(ctx context.Context, c *sql.Conn, q, pat string, mine []string) (n, nAdmin int, users map[string]int, err error) {
	rows, err := c.QueryContext(ctx, q, pat)
	if err != nil {
		return 0, 0, nil, err
	}
	defer func() { _ = rows.Close() }()
	users = map[string]int{}
	for rows.Next() {
		var u, id string
		if err := rows.Scan(&u, &id); err != nil {
			return 0, 0, nil, err
		}
		if slices.Contains(mine, id) {
			continue
		}
		n++
		if u == "AM_TEST_ADMIN" {
			nAdmin++
		}
		users[u]++
	}
	return n, nAdmin, users, rows.Err()
}

// TestLeftoverRuns lists every amtest_ name of another run that the test
// admin can see (otherRunNames; on Oracle the roles the account holds, the
// database-wide role check being adbsetup's DBA_ROLES scan as ADMIN). Set
// AGENTMESH_TEST_LEFTOVERS: "quiescent" fails on any such name (run it when
// no other suite runs); "sample" only logs them (beside running suites).
func TestLeftoverRuns(t *testing.T) {
	mode := os.Getenv("AGENTMESH_TEST_LEFTOVERS")
	switch mode {
	case "":
		t.Skip("AGENTMESH_TEST_LEFTOVERS is not set")
	case "quiescent", "sample":
	default:
		t.Fatalf("AGENTMESH_TEST_LEFTOVERS is %q, want quiescent or sample", mode)
	}
	EachEngine(t, func(t *testing.T, env *Env) {
		others, err := otherRunNames(t.Context(), pinnedOf(t, env.Admin()), env.Engine, env.RunID)
		if err != nil {
			t.Fatal(DescribeError("list other runs", err))
		}
		if mode == "quiescent" && len(others) > 0 {
			t.Fatalf("other runs' names left: %v", others)
		}
		t.Logf("other runs' names: %v", others)
	})
}
