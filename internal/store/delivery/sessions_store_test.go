//go:build store

package delivery_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func sessionStore(db *store.DB, bound int) *delivery.Store {
	return sessionStoreWithLimit(db, bound, 10)
}

func sessionStoreWithLimit(db *store.DB, bound, limit int) *delivery.Store {
	return delivery.NewStore(db, channels.NewStore(db), delivery.Options{
		MaxSessionsPerIdentity: limit,
		Inboxes:                true, SessionLease: time.Minute, SessionRetention: time.Hour, CatchupMaxAge: time.Hour, CatchupMaxMessages: bound,
	})
}

func doOpen(ctx context.Context, db *store.DB, s *delivery.Store, who int64, p delivery.OpenParams) (out delivery.Opened, err error) {
	err = db.InTx(ctx, func(tx *sql.Tx) error {
		v, e := idrow.LockLive(ctx, tx, db.Dialect(), who)
		if e != nil {
			return e
		}
		p.Identity = v
		out, e = s.Open(ctx, tx, p)
		return e
	})
	return
}

func openFor(t *testing.T, db *store.DB, s *delivery.Store, who int64, p delivery.OpenParams) delivery.Opened {
	t.Helper()
	v, err := doOpen(t.Context(), db, s, who, p)
	if err != nil {
		t.Fatal(err)
	}
	if v.View.ID() <= 0 || v.View.IdentityID() != who || v.View.State() != access.SessionLive || v.LeaseExpiresAt.IsZero() || !credential.WellFormed(credential.ResumeToken, v.ResumeToken.Reveal()) {
		t.Fatal("invalid session result")
	}
	return v
}

func closeFor(t *testing.T, db *store.DB, s *delivery.Store, who, id int64) bool {
	t.Helper()
	var closed bool
	if err := db.InTx(t.Context(), func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(t.Context(), tx, db.Dialect(), who); err != nil {
			return err
		}
		var err error
		closed, err = s.Close(t.Context(), tx, who, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return closed
}

func TestRule_delivery_47_SessionCap(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		a := fixture.NewAgent(t, env)
		s := sessionStoreWithLimit(db, 100, 1)
		first := openFor(t, db, s, a.ID, delivery.OpenParams{})
		refusedOpen(t, env, s, a.ID, delivery.OpenParams{Hint: "waiting"})
		// A different identity's live session consumes only its own slot.
		other := fixture.NewAgent(t, env)
		foreign := openFor(t, db, s, other.ID, delivery.OpenParams{})
		refusedOpen(t, env, s, a.ID, delivery.OpenParams{ResumeToken: foreign.ResumeToken})
		if !closeFor(t, db, s, a.ID, first.View.ID()) {
			t.Fatal("close did not free the first slot")
		}
		next := openFor(t, db, s, a.ID, delivery.OpenParams{Hint: "waiting"})
		if next.View.DisplayName() != a.Name+"/waiting" {
			t.Fatal("a refused open consumed a display name")
		}
		// An unusable token falls through to a fresh open and counts too.
		refusedOpen(t, env, s, a.ID, delivery.OpenParams{ResumeToken: first.ResumeToken})
		fixture.MoveSessionLease(t, env, next.View.ID(), 0)
		refusedOpen(t, env, s, a.ID, delivery.OpenParams{}) // still live during SessionGrace
		fixture.MoveSessionLease(t, env, next.View.ID(), -time.Minute)
		fresh := openFor(t, db, s, a.ID, delivery.OpenParams{ResumeToken: first.ResumeToken})
		if fresh.Resumed || fresh.View.ID() == first.View.ID() {
			t.Fatal("expected a new session after lapse")
		}
	})
}

func TestSessionCap_ResumeLive(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		a := fixture.NewAgent(t, env)
		s := sessionStoreWithLimit(db, 100, 1)
		first := openFor(t, db, s, a.ID, delivery.OpenParams{})
		resumed := openFor(t, db, s, a.ID, delivery.OpenParams{ResumeToken: first.ResumeToken})
		if !resumed.Resumed || resumed.View.ID() != first.View.ID() || resumed.ResumeToken.Reveal() == first.ResumeToken.Reveal() {
			t.Fatal("live resume failed to rotate in place")
		}
		refusedOpen(t, env, s, a.ID, delivery.OpenParams{ResumeToken: first.ResumeToken})
	})
}

func TestSessionCap_ResumeLapsedAtCap(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		a := fixture.NewAgent(t, env)
		s := sessionStoreWithLimit(db, 100, 1)
		first := openFor(t, db, s, a.ID, delivery.OpenParams{Hint: "first"})
		fixture.MoveSessionLease(t, env, first.View.ID(), -time.Minute)
		second := openFor(t, db, s, a.ID, delivery.OpenParams{})
		type sessionState struct {
			who, next, last, generation int64
			name, hash                  string
			hint                        sql.NullString
			opened, lease               time.Time
			closed                      sql.NullTime
			pending                     sql.NullInt64
		}
		state := func() (v sessionState) {
			//nolint:gosec // Only the dialect placeholder is interpolated.
			err := db.SQL().QueryRowContext(t.Context(), "SELECT identity_id,display_name,hint,resume_hash,opened_at,lease_expires_at,closed_at,next_batch_no,last_acked_batch,pending_batch_no,watch_generation FROM sessions WHERE id="+db.Dialect().Placeholder(1), first.View.ID()).Scan(&v.who, &v.name, &v.hint, &v.hash, &v.opened, &v.lease, &v.closed, &v.next, &v.last, &v.pending, &v.generation)
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		before := state()
		params := delivery.OpenParams{ResumeToken: first.ResumeToken}
		refusedOpen(t, env, s, a.ID, params)
		if state() != before {
			t.Fatal("refused resume changed the stored session")
		}
		if !closeFor(t, db, s, a.ID, second.View.ID()) {
			t.Fatal("expected live session to close")
		}
		resumed := openFor(t, db, s, a.ID, params)
		if !resumed.Resumed || resumed.View.ID() != first.View.ID() || state().hash == before.hash {
			t.Fatal("original token did not resume and rotate after a slot opened")
		}
	})
}

func TestSessionCap_Lowered(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		r := newReceiver(t, env, 1)
		who := r.caller.IdentityID()
		high := sessionStoreWithLimit(db, 100, 13)
		lapsed := openFor(t, db, high, who, delivery.OpenParams{})
		fixture.MoveSessionLease(t, env, lapsed.View.ID(), -time.Minute)
		sessions := []delivery.Opened{r.session}
		for len(sessions) < 12 {
			sessions = append(sessions, openFor(t, db, high, who, delivery.OpenParams{}))
		}
		seq := r.send(t, 0, nil, "", "before lowering")
		s := sessionStoreWithLimit(db, 100, 10)
		refusedOpen(t, env, s, who, delivery.OpenParams{})
		refusedOpen(t, env, s, who, delivery.OpenParams{ResumeToken: lapsed.ResumeToken})
		fixture.MoveSessionLease(t, env, lapsed.View.ID(), -2*time.Hour)
		refusedOpen(t, env, s, who, delivery.OpenParams{ResumeToken: lapsed.ResumeToken})
		for _, v := range sessions {
			r.session = openFor(t, db, s, who, delivery.OpenParams{ResumeToken: v.ResumeToken})
			if !r.session.Resumed || r.session.View.ID() != v.View.ID() {
				t.Fatal("lowering refused a live resume")
			}
			if _, err := s.Touch(ctx, who, v.View.ID()); err != nil {
				t.Fatal(err)
			}
			checkMessages(t, r.receive(t, r.params(100, "")), seq)
		}
		for _, v := range sessions {
			if !closeFor(t, db, s, who, v.View.ID()) {
				t.Fatal("expected a live session")
			}
		}
		openFor(t, db, s, who, delivery.OpenParams{})
	})
}

func TestSessionCap_Concurrent(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		openFor(t, env.DB, sessionStoreWithLimit(env.DB, 100, 2), a.ID, delivery.OpenParams{})
		_, _, err := overlappingFreshOpens(t, env, a.ID, 2, "")
		if !errors.Is(err, delivery.ErrSessionLimit) {
			t.Fatalf("second open: %v, want session limit", err)
		}
		ctx := t.Context()
		var n int
		if err := env.DB.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE identity_id="+env.DB.Dialect().Placeholder(1), a.ID).Scan(&n); err != nil || n != 2 {
			t.Fatalf("sessions=%d want 2, err=%v", n, err)
		}
	})
}

func TestRule_delivery_02_DisplayNames(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		s := sessionStore(env.DB, 100)
		check := func(hint, suffix string) int64 {
			t.Helper()
			v := openFor(t, env.DB, s, a.ID, delivery.OpenParams{Hint: hint})
			if v.View.DisplayName() != a.Name+suffix {
				t.Fatalf("got %q want %q", v.View.DisplayName(), a.Name+suffix)
			}
			return v.View.ID()
		}
		first := check("", "")
		second := check("", "-2")
		fixture.MoveSessionLease(t, env, second, -time.Minute)
		check("", "-3")
		check("hint", "/hint")
		check("hint", "/hint-2")
		if !closeFor(t, env.DB, s, a.ID, first) {
			t.Fatal("did not close")
		}
		check("", "")
		fixture.MoveSessionLease(t, env, second, -2*time.Hour)
		check("", "-2")
	})
}

// Keep the first fresh open at the insert until a second pool is waiting
// for its identity lock. Only the second open may fail.
func overlappingFreshOpens(t *testing.T, env *storetest.Env, who int64, limit int, hint string) (delivery.Opened, delivery.Opened, error) {
	t.Helper()
	other := env.SecondPool(t)
	reached, release := hook.Pause(t, "delivery.open.before_insert")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	var wg sync.WaitGroup
	defer func() { release(); cancel(); wg.Wait() }()
	if err := other.SQL().PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	start := func(db *store.DB, out *delivery.Opened) chan error {
		done := make(chan error, 1)
		wg.Go(func() {
			var err error
			*out, err = doOpen(ctx, db, sessionStoreWithLimit(db, 100, limit), who, delivery.OpenParams{Hint: hint})
			done <- err
		})
		return done
	}
	var x, y delivery.Opened
	first := start(env.DB, &x)
	select {
	case <-reached:
	case err := <-first:
		t.Fatalf("early open: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	second := start(other, &y)
	env.WaitForLockWaiter(t, second)
	release()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	err := <-second
	return x, y, err
}

func TestOpen_ConcurrentSameHint(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		x, y, err := overlappingFreshOpens(t, env, a.ID, 10, "same")
		if err != nil || x.View.DisplayName() != a.Name+"/same" || y.View.DisplayName() != a.Name+"/same-2" || x.View.ID() == y.View.ID() {
			t.Fatalf("overlapping opens: %q, %q: %v", x.View.DisplayName(), y.View.DisplayName(), err)
		}
	})
}

// Keep the first open uncommitted while the second pool tries the same
// request. Only the second open may fail.
func competingOpens(t *testing.T, env *storetest.Env, who int64, params delivery.OpenParams) (delivery.Opened, delivery.Opened, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	db, other := env.DB, env.SecondPool(t)

	if err := other.SQL().PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	tx, err := db.SQL().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	caller, err := idrow.LockLive(ctx, tx, db.Dialect(), who)
	if err != nil {
		t.Fatal(err)
	}
	params.Identity = caller
	first, err := sessionStore(db, 100).Open(ctx, tx, params)
	if err != nil {
		t.Fatal(err)
	}
	var second delivery.Opened
	done := make(chan error, 1)
	go func() {
		var e error
		second, e = doOpen(ctx, other, sessionStore(other, 100), who, params)
		done <- e
	}()
	env.WaitForLockWaiter(t, done)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	err = <-done
	return first, second, err
}

// Only the winner keeps the original session when the token is reused.
func TestResume_ConcurrentSingleUse(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		original := openFor(t, env.DB, sessionStore(env.DB, 100), a.ID, delivery.OpenParams{})
		first, second, err := competingOpens(t, env, a.ID, delivery.OpenParams{ResumeToken: original.ResumeToken})
		if err != nil {
			t.Fatal(err)
		}
		if !first.Resumed || first.View.ID() != original.View.ID() || second.Resumed || second.View.ID() == original.View.ID() {
			t.Fatal("one token did not yield exactly one resume and one fresh session")
		}
		if first.ResumeToken.Reveal() == original.ResumeToken.Reveal() || second.ResumeToken.Reveal() == first.ResumeToken.Reveal() {
			t.Fatal("concurrent opens did not issue distinct new tokens")
		}
	})
}

// The losing open must count the winner's committed row (delivery-46).
func TestSession_UnclosedLastSlot(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		who := fixture.NewAgent(t, env).ID
		openFor(t, db, sessionStore(db, 100), who, delivery.OpenParams{})
		fixture.FillLapsed(t, env, who, 199)
		if _, _, err := competingOpens(t, env, who, delivery.OpenParams{}); !errors.Is(err, delivery.ErrUnclosedSessionLimit) {
			t.Fatalf("competing open: %v, want session limit", err)
		}
		var count int
		if err := db.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sessions WHERE closed_at IS NULL AND identity_id="+db.Dialect().Placeholder(1), who).Scan(&count); err != nil || count != 200 {
			t.Fatalf("unclosed after competing opens: %d, want 200, err=%v", count, err)
		}
	})
}

// A renewal queued behind Close must observe the committed tombstone.
func TestClose_QueuedRenewal(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		a := fixture.NewAgent(t, env)
		db, other := env.DB, env.SecondPool(t)
		s := sessionStore(db, 100)
		v := openFor(t, db, s, a.ID, delivery.OpenParams{})
		if err := other.SQL().PingContext(ctx); err != nil {
			t.Fatal(err)
		}
		id := v.View.ID()
		fixture.MoveSessionLease(t, env, id, 15*time.Second)
		before := fixture.ReadSessionLease(t, db, id)
		tx, err := db.SQL().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := idrow.LockLive(ctx, tx, db.Dialect(), a.ID); err != nil {
			t.Fatal(err)
		}
		if closed, err := s.Close(ctx, tx, a.ID, id); err != nil || !closed {
			t.Fatalf("close: %v, %v", closed, err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := sessionStore(other, 100).ResolveSession(ctx, a.ID, delivery.FormatSessionID(id))
			done <- err
		}()
		env.WaitForLockWaiter(t, done)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, ports.ErrSessionNotFound) {
			t.Fatalf("renew after close: %v", err)
		}
		if !before.Equal(fixture.ReadSessionLease(t, db, id)) {
			t.Fatal("renew extended a closed session")
		}
	})
}

func TestRule_delivery_03_LeaseAndStates(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		a := fixture.NewAgent(t, env)
		s := sessionStore(db, 100)
		v := openFor(t, db, s, a.ID, delivery.OpenParams{})
		if !v.LeaseExpiresAt.Equal(fixture.ReadSessionLease(t, db, v.View.ID())) {
			t.Error("expiry differs from stored lease")
		}
		for _, tc := range []struct {
			offset time.Duration
			want   access.SessionState
		}{
			{-4 * time.Second, access.SessionLive}, {-6 * time.Second, access.SessionLapsed}, {-time.Hour - 6*time.Second, access.SessionGone},
		} {
			fixture.MoveSessionLease(t, env, v.View.ID(), tc.offset)
			got, err := s.SessionView(ctx, db.SQL(), a.ID, delivery.FormatSessionID(v.View.ID()))
			if err != nil || got.State() != tc.want || got.ID() != v.View.ID() {
				t.Errorf("offset %v: state %v, want %v: %v", tc.offset, got.State(), tc.want, err)
			}
		}
	})
}

// A batch survives a resume but not a close. Seed a pending batch directly
// until receive is wired, with real references to the inbox subscription.
func seedPending(t *testing.T, db *store.DB, sessionID int64) {
	t.Helper()
	p := db.Dialect().Placeholder
	for _, q := range []string{
		"UPDATE sessions SET pending_batch_no=3,next_batch_no=4,last_acked_batch=2 WHERE id=" + p(1),
		"INSERT INTO batch_channels (session_id,subscription_id,channel_id,end_seq) SELECT c.session_id,s.id,s.channel_id,8 FROM cursors c JOIN subscriptions s ON c.subscription_id=s.id WHERE c.session_id=" + p(1),
		"INSERT INTO batch_items (session_id,seq,channel_id) SELECT session_id,end_seq,channel_id FROM batch_channels WHERE session_id=" + p(1),
	} {
		if _, err := db.SQL().ExecContext(t.Context(), q, sessionID); err != nil {
			t.Fatal(err)
		}
	}
}

func checkPending(t *testing.T, db *store.DB, sessionID int64, want int) {
	t.Helper()
	p := db.Dialect().Placeholder
	for _, q := range []string{
		"SELECT COUNT(*) FROM cursors WHERE session_id=" + p(1),
		"SELECT COUNT(*) FROM batch_channels WHERE end_seq=8 AND session_id=" + p(1),
		"SELECT COUNT(*) FROM batch_items WHERE seq=8 AND session_id=" + p(1),
		"SELECT COUNT(*) FROM sessions WHERE pending_batch_no=3 AND next_batch_no=4 AND last_acked_batch=2 AND id=" + p(1),
	} {
		var n int
		if err := db.SQL().QueryRowContext(t.Context(), q, sessionID).Scan(&n); err != nil || n != want {
			t.Fatalf("%s: count %d, want %d, %v", q, n, want, err)
		}
	}
}

func TestRule_delivery_04_Resume(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db := env.DB
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		s := sessionStore(db, 100)
		v := openFor(t, db, s, a.ID, delivery.OpenParams{Hint: "first"})
		sid := v.View.ID()
		seedPending(t, db, sid)
		try := func(who int64, old delivery.Opened, want bool) delivery.Opened {
			t.Helper()
			got := openFor(t, db, s, who, delivery.OpenParams{Hint: "ignored", ResumeToken: old.ResumeToken})
			if got.Resumed != want || (got.View.ID() == old.View.ID()) != want || got.ResumeToken.Reveal() == old.ResumeToken.Reveal() {
				t.Fatalf("unexpected resume outcome, want resumed=%v", want)
			}
			if want && got.View.DisplayName() != old.View.DisplayName() {
				t.Error("changed display name")
			}
			return got
		}
		try(b.ID, v, false)
		live := try(a.ID, v, true)
		try(a.ID, v, false)
		fixture.MoveSessionLease(t, env, sid, -time.Minute)
		resumed := try(a.ID, live, true)
		checkPending(t, db, sid, 1)
		if !closeFor(t, db, s, a.ID, sid) {
			t.Fatal("close after resume failed")
		}
		try(a.ID, resumed, false)
		gone := openFor(t, db, s, a.ID, delivery.OpenParams{})
		fixture.MoveSessionLease(t, env, gone.View.ID(), -2*time.Hour)
		try(a.ID, gone, false)
	})
}

func TestRule_delivery_05_Close(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		a := fixture.NewAgent(t, env)
		s := sessionStore(db, 100)
		p := db.Dialect().Placeholder
		if _, err := db.SQL().ExecContext(ctx, "UPDATE subscriptions SET acked_seq=5 WHERE identity_id="+p(1), a.ID); err != nil {
			t.Fatal(err)
		}
		v := openFor(t, db, s, a.ID, delivery.OpenParams{})
		id := v.View.ID()
		seedPending(t, db, id)
		checkPending(t, db, id, 1)
		_, before, err := counters.Read(ctx, db.SQL(), db.Dialect())
		if err != nil {
			t.Fatal(err)
		}
		if !closeFor(t, db, s, a.ID, id) || closeFor(t, db, s, a.ID, id) {
			t.Fatal("close was not idempotent")
		}
		checkPending(t, db, id, 0)
		var gen, acked int64
		var closed time.Time
		if err := db.SQL().QueryRowContext(ctx, "SELECT watch_generation,closed_at FROM sessions WHERE id="+p(1), id).Scan(&gen, &closed); err != nil || gen != 1 || closed.IsZero() {
			t.Fatalf("generation %d closed %v: %v", gen, closed, err)
		}
		_, after, err := counters.Read(ctx, db.SQL(), db.Dialect())
		if err != nil || after != before+1 {
			t.Errorf("watch counter %d -> %d: %v", before, after, err)
		}
		if err := db.SQL().QueryRowContext(ctx, "SELECT acked_seq FROM subscriptions WHERE identity_id="+p(1), a.ID).Scan(&acked); err != nil || acked != 5 {
			t.Errorf("identity mark %d: %v", acked, err)
		}
	})
}

// Check statement execution as well as rollback: repeated refusals must
// never repeatedly clean an expired set and then roll it back.
func refusedOpen(t *testing.T, env *storetest.Env, s *delivery.Store, who int64, params delivery.OpenParams) {
	t.Helper()
	traceSessions(t, env, func(db *store.DB, tx *sql.Tx, trace *retireTrace) error {
		ctx := t.Context()
		v, err := idrow.LockLive(ctx, tx, db.Dialect(), who)
		if err != nil {
			return err
		}
		params.Identity = v
		trace.log = nil
		opened, err := s.Open(ctx, tx, params)
		if !errors.Is(err, delivery.ErrSessionLimit) || opened.View.ID() != 0 || !opened.ResumeToken.IsZero() {
			t.Fatal("expected a session refusal without a token")
		}
		if !slices.ContainsFunc(trace.log, func(q string) bool {
			return strings.HasPrefix(q, "SELECT COUNT(*),COUNT(CASE WHEN LEASE_EXPIRES_AT") && strings.Contains(q, " FROM SESSIONS WHERE IDENTITY_ID=")
		}) {
			t.Fatal("refusal trace missing session count")
		}
		for _, q := range trace.log {
			if !strings.HasPrefix(q, "SELECT ") {
				t.Fatal("refusal attempted a write")
			}
		}
		return nil
	})
}

func TestRule_delivery_46_UnclosedLimit(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		db, ctx := env.DB, t.Context()
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		s := sessionStore(db, 100)
		old := openFor(t, db, s, a.ID, delivery.OpenParams{})
		id := old.View.ID()
		seedPending(t, db, id)
		fixture.MoveSessionLease(t, env, id, -time.Minute)
		err := db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := idrow.LockLive(ctx, tx, db.Dialect(), b.ID); err != nil {
				return err
			}
			_, err := s.Close(ctx, tx, b.ID, id)
			return err
		})
		if !errors.Is(err, ports.ErrSessionNotFound) {
			t.Fatalf("foreign close: %v", err)
		}
		checkPending(t, db, id, 1)
		fixture.FillLapsed(t, env, a.ID, 199)
		openFor(t, db, s, a.ID, delivery.OpenParams{})
		refusedOpen(t, env, s, a.ID, delivery.OpenParams{})
		foreign := openFor(t, db, s, b.ID, delivery.OpenParams{})
		refusedOpen(t, env, s, a.ID, delivery.OpenParams{ResumeToken: foreign.ResumeToken})
		resumed := openFor(t, db, s, a.ID, delivery.OpenParams{ResumeToken: old.ResumeToken})
		if !resumed.Resumed || resumed.View.ID() != id {
			t.Fatal("valid resume lost at capacity")
		}
		checkPending(t, db, id, 1)
		fixture.MoveSessionLease(t, env, id, -2*time.Hour)
		before := countsForRetire(t, db)
		fresh := openFor(t, db, s, a.ID, delivery.OpenParams{ResumeToken: resumed.ResumeToken})
		if fresh.Resumed || fresh.View.ID() == id || fresh.View.DisplayName() != old.View.DisplayName() {
			t.Fatal("expired session retained its slot or name")
		}
		checkPending(t, db, id, 0)
		if countsForRetire(t, db) != before {
			t.Fatal("expiry bumped a counter")
		}
	})
}

func TestSession_OverLimitRollsBack(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		a := fixture.NewAgent(t, env)
		var logs bytes.Buffer
		s := delivery.NewStore(db, channels.NewStore(db), delivery.Options{MaxSessionsPerIdentity: 10, Log: slog.New(slog.NewJSONHandler(&logs, nil)), SessionLease: time.Minute, SessionRetention: time.Hour, CatchupMaxAge: time.Hour, CatchupMaxMessages: 100, Inboxes: true})
		old := openFor(t, db, s, a.ID, delivery.OpenParams{})
		seedPending(t, db, old.View.ID())
		fixture.FillLapsed(t, env, a.ID, 201)
		d := db.Dialect()
		expireSessions(t, env, a.ID)
		for _, retire := range []bool{false, true} {
			logs.Reset()
			traceSessions(t, env, func(db *store.DB, tx *sql.Tx, trace *retireTrace) error {
				var err error
				if retire {
					if err := markRetired(ctx, db, tx, a.ID); err != nil {
						return err
					}
					trace.log = nil
					err = s.OnRetire(ctx, tx, a.ID)
				} else {
					v, lockErr := idrow.LockLive(ctx, tx, db.Dialect(), a.ID)
					if lockErr != nil {
						return lockErr
					}
					trace.log = nil
					_, err = s.Open(ctx, tx, delivery.OpenParams{Identity: v})
				}
				if err == nil || !strings.Contains(err.Error(), "delivery: session cleanup exceeds limit") {
					t.Fatalf("expected overflow rollback, retire=%v", retire)
				}
				for _, q := range trace.log {
					if !strings.HasPrefix(q, "SELECT ") {
						t.Fatal("overflow attempted a write")
					}
				}
				return nil
			})
			var event struct {
				Identity int64 `json:"identity_id"`
				Count    int
				Msg      string
			}
			if err := json.Unmarshal(logs.Bytes(), &event); err != nil || event.Identity != a.ID || event.Count != 201 || event.Msg != "delivery: session cleanup exceeds limit" {
				t.Fatal("expected one overflow log with owner and count")
			}
			var n int
			if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions s JOIN identities i ON i.id=s.identity_id WHERE i.id="+d.Placeholder(1)+" AND i.retired_at IS NULL AND s.closed_at IS NULL", a.ID).Scan(&n); err != nil || n != 201 {
				t.Fatalf("retained %d unclosed rows", n)
			}
			checkPending(t, db, old.View.ID(), 1)
		}
	})
}

func TestRule_delivery_07_LapsedAndGone(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		s := sessionStore(db, 100)
		for _, tc := range []struct {
			offset time.Duration
			want   error
		}{{-time.Minute, ports.ErrSessionLapsed}, {-2 * time.Hour, ports.ErrSessionNotFound}} {
			id := openFor(t, db, s, a.ID, delivery.OpenParams{}).View.ID()
			sid := delivery.FormatSessionID(id)
			fixture.MoveSessionLease(t, env, id, tc.offset)
			before := fixture.ReadSessionLease(t, db, id)
			if _, err := s.Touch(ctx, a.ID, id); !errors.Is(err, tc.want) {
				t.Errorf("touch: %v, want %v", err, tc.want)
			}
			if _, err := s.ResolveSession(ctx, a.ID, sid); !errors.Is(err, tc.want) {
				t.Errorf("resolver: %v, want %v", err, tc.want)
			}
			if _, err := s.ResolveSession(ctx, b.ID, sid); !errors.Is(err, ports.ErrSessionNotFound) {
				t.Errorf("foreign resolver: %v", err)
			}
			if !closeFor(t, db, s, a.ID, id) || !before.Equal(fixture.ReadSessionLease(t, db, id)) {
				t.Error("close did not end the session or changed its lease")
			}
		}
	})
}

// Authentication may have preceded a concurrent retirement. Once a
// header parses, the caller's retirement takes precedence over the state
// of their session, including a foreign or unknown ID.
func TestSession_CheckAfterRetirement(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		a, b := fixture.NewAgent(t, env), fixture.NewAgent(t, env)
		s := sessionStore(db, 100)
		own := openFor(t, db, s, a.ID, delivery.OpenParams{})
		foreign := openFor(t, db, s, b.ID, delivery.OpenParams{})
		d := db.Dialect()
		if _, err := db.SQL().ExecContext(ctx, "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+d.Placeholder(1), a.ID); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			sid  string
			want error
		}{
			{delivery.FormatSessionID(own.View.ID()), ports.ErrRetired},
			{delivery.FormatSessionID(foreign.View.ID()), ports.ErrRetired},
			{"invalid", ports.ErrSessionNotFound},
		} {
			check := s.CheckSession(ctx, a.ID, tc.sid)
			_, renew := s.ResolveSession(ctx, a.ID, tc.sid)
			if !errors.Is(check, tc.want) || !errors.Is(renew, tc.want) {
				t.Errorf("preflight %v, renewal %v, want both %v", check, renew, tc.want)
			}
		}
	})
}

func TestRule_delivery_08_Resolver(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		ctx, db := t.Context(), env.DB
		a := fixture.NewAgent(t, env)
		s := sessionStore(db, 100)
		v := openFor(t, db, s, a.ID, delivery.OpenParams{})
		id := v.View.ID()
		sid := delivery.FormatSessionID(id)
		fixture.MoveSessionLease(t, env, id, 10*time.Second)
		before := fixture.ReadSessionLease(t, db, id)
		got, err := s.ResolveSession(ctx, a.ID, sid)
		if err != nil || got != v.View || !fixture.ReadSessionLease(t, db, id).After(before) {
			t.Fatalf("resolver did not renew: %v", err)
		}
		// An armed watch may extend the lease past the usual renewal time.
		fixture.MoveSessionLease(t, env, id, time.Hour)
		extended := fixture.ReadSessionLease(t, db, id)
		if _, err := s.ResolveSession(ctx, a.ID, sid); err != nil || !fixture.ReadSessionLease(t, db, id).Equal(extended) {
			t.Fatalf("resolver shortened watch: %v", err)
		}
		if expiry, err := s.Touch(ctx, a.ID, id); err != nil || !expiry.Equal(extended) {
			t.Fatalf("touch shortened watch: %v", err)
		}
		r := openFor(t, db, s, a.ID, delivery.OpenParams{ResumeToken: v.ResumeToken})
		if !r.Resumed || !r.LeaseExpiresAt.Equal(extended) {
			t.Error("resume shortened watch")
		}
		if !closeFor(t, db, s, a.ID, id) {
			t.Fatal("close failed")
		}
		if _, err := s.ResolveSession(ctx, a.ID, sid); !errors.Is(err, ports.ErrSessionNotFound) {
			t.Fatalf("closed session: %v", err)
		}
	})
}

func TestRule_delivery_20_CursorPerChannel(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		other := fixture.NewAgent(t, env)
		ch := fixture.NewChannel(t, env, a)
		for _, who := range []int64{a.ID, other.ID} {
			if _, _, err := subscribe(t.Context(), env.DB, who, ch, true); err != nil {
				t.Fatal(err)
			}
		}
		sid, err := strconv.ParseInt(fixture.OpenSession(t, env, a), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		p := env.DB.Dialect().Placeholder
		var total, own int
		if err := env.DB.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*),COUNT(CASE WHEN s.identity_id="+p(1)+" THEN 1 END) FROM cursors c JOIN subscriptions s ON c.subscription_id=s.id WHERE c.session_id="+p(2), a.ID, sid).Scan(&total, &own); err != nil || total != 2 || own != 2 {
			t.Fatalf("got %d cursors (%d owned), want channel and inbox: %v", total, own, err)
		}
	})
}
