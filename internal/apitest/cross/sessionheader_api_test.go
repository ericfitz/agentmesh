//go:build apitest

package cross

import (
	"bytes"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

func TestRule_delivery_08_HeaderOnEveryWrite(t *testing.T) {
	in := apitest.StartReal(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	person := fixture.NewAgent(t, in.Env, fixture.WithHuman())
	// Separate target sets keep the named and unnamed requests independent.
	named, unnamed := sweepWrites(t, in, admin, person), sweepWrites(t, in, admin, person)
	// delivery-08: every implemented mutating operation except the OAuth
	// endpoints and the five that name their session in the path. search is a POST
	// whose only write, a serve count, is no mutation by the caller: it declares
	// no session header.
	implemented, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	table, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, op := range table.All() {
		if implemented[op.ID] && op.Method != "GET" && !op.OAuth &&
			!slices.Contains([]string{"openSession", "closeSession", "touchSession", "receive", "peek", "watch", "search"}, op.ID) {
			want = append(want, op.ID)
		}
	}
	if got := slices.Sorted(maps.Keys(named)); !slices.Equal(got, want) {
		t.Fatalf("sweep covers %v, delivery-08 applies to %v", got, want)
	}
	own := fixture.OpenSession(t, in.Env, admin)
	foreign := fixture.OpenSession(t, in.Env, fixture.NewAgent(t, in.Env))
	gone := fixture.OpenSession(t, in.Env, admin)
	personOwn, personGone := fixture.OpenSession(t, in.Env, person), fixture.OpenSession(t, in.Env, person)
	for id, r := range named {
		t.Run(id, func(t *testing.T) {
			caller, own, gone := admin, own, gone
			if needsHuman(id) {
				caller, own, gone = person, personOwn, personGone
			}
			// Set the lease against the database clock just before each request.
			// A refusal must leave the selected lease untouched.
			// One snapshot before all the refusals and one after them: reading
			// every table around each request is most of this test's time on
			// Oracle. The sessions table, which the lease moves change, is
			// compared around each request instead.
			write := func(sid string, offset time.Duration, want int) []byte {
				t.Helper()
				row, ok := delivery.ParseSessionID(sid)
				if !ok {
					t.Fatal("invalid fixture session")
				}
				fixture.MoveSessionLease(t, in.Env, row, offset)
				before := fixture.ReadSessionLease(t, in.Env.DB, row)
				sessions := rowHashes(t, in, "sessions")
				st, raw := r.do(t, in, &caller, "Agentmesh-Session", sid)
				after := fixture.ReadSessionLease(t, in.Env.DB, row)
				if st != want {
					t.Fatalf("named write HTTP %d, want %d", st, want)
				}
				switch want {
				case 404:
					requireRefusal(t, st, raw, 404, "The object was not found.")
				case 409:
					if code, retryable, _ := in.Problem(t, raw); code != "session_lapsed" || retryable {
						t.Fatal("want nonretryable session_lapsed")
					}
				}
				if want >= 400 {
					if !after.Equal(before) {
						t.Fatal("refusal changed the selected lease")
					}
					if !maps.Equal(sessions, rowHashes(t, in, "sessions")) {
						t.Fatal("refusal changed sessions")
					}
				}
				if want < 400 && !after.After(before) {
					t.Fatal("live session lease did not advance")
				}
				return raw
			}
			rows := snapshotTables(t, in)
			delete(rows, "sessions")
			// 40s stays below the 60s lease.
			live := write(foreign, 40*time.Second, 404)
			lapsed := write(foreign, -time.Minute, 404)
			expired := write(gone, -48*time.Hour, 404)
			sessions := rowHashes(t, in, "sessions")
			st, never := r.do(t, in, &caller, "Agentmesh-Session", delivery.FormatSessionID(absentID))
			if st != 404 || !bytes.Equal(live, never) {
				t.Fatal("a never-existed session differs from a foreign one")
			}
			if !maps.Equal(sessions, rowHashes(t, in, "sessions")) {
				t.Fatal("a never-existed session changed sessions")
			}
			if !bytes.Equal(live, lapsed) || !bytes.Equal(live, expired) {
				t.Fatal("session state changed the not_found body")
			}
			write(own, -time.Minute, 409)
			assertTablesUnchanged(t, in, rows)
			ok := shapeStatus(id)
			write(own, 40*time.Second, ok)
			if st, _ := unnamed[id].do(t, in, &caller); st != ok {
				t.Fatalf("without the header HTTP %d, want %d", st, ok)
			}
		})
	}
}
