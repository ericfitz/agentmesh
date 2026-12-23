//go:build apitest

package delivery

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

const (
	retireRID      = "da000099-0000-4000-8000-000000009438"
	missingChannel = "/v1/channels/9007199254740991"
	beforeRetire   = "identity.retire.before_lock"
)

type raceRequest struct {
	in           *apitest.Instance
	actor        *fixture.Agent
	method, path string
	body         any
	key          string
}

func (q raceRequest) run(ctx context.Context) watchAnswer {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	headers := []string{"X-Request-Id", retireRID}
	if q.key != "" {
		headers = append(headers, "Idempotency-Key", q.key)
	}
	status, raw, err := q.in.TryDo(ctx, q.method, q.path, q.actor, q.body, headers...)
	return watchAnswer{status, raw, err}
}

func (q raceRequest) check(t *testing.T, a watchAnswer, want int) []byte {
	t.Helper()
	if a.err != nil || a.status != want {
		t.Fatalf("%s: HTTP %d, want %d (transport failure=%t)", q.method, a.status, want, a.err != nil)
	}
	return a.raw
}

// Compare the entire problem, including detail, with the same request
// made using an invalid bearer or a channel that has never existed.
func (q raceRequest) refused(t *testing.T, got watchAnswer, missing string) {
	t.Helper()
	want, code := 401, "unauthenticated"
	if missing != "" {
		want, code = 404, "not_found"
		q.path = missing
	} else {
		q.actor = &fixture.Agent{Token: "invalid"}
	}
	ref := q.run(t.Context())
	q.check(t, ref, want)
	q.check(t, got, want)
	expectSubProblem(t, q.in, got.status, got.raw, want, code)
	var p api.Problem
	if json.Unmarshal(got.raw, &p) != nil || p.RequestId != retireRID || !bytes.Equal(got.raw, ref.raw) {
		t.Fatal("retirement changed the error response")
	}
}

// The test owns both the pause and its worker. Cleanup must release and
// join even if an assertion on the competing replica fails.
func (q raceRequest) pause(t *testing.T, point string) func() watchAnswer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	reached, release := hook.Pause(t, point)
	done := make(chan watchAnswer, 1)
	var wg sync.WaitGroup
	t.Cleanup(func() { release(); cancel(); wg.Wait() })
	wg.Go(func() { done <- q.run(ctx) })
	select {
	case <-reached:
	case a := <-done:
		t.Fatalf("HTTP %d before %s", a.status, point)
	case <-ctx.Done():
		t.Fatalf("timeout before %s", point)
	}
	return func() watchAnswer {
		t.Helper()
		select {
		case a := <-done:
			t.Fatalf("HTTP %d while paused at %s", a.status, point)
		default:
		}
		release()
		return <-done
	}
}

type retirement struct {
	receiving   // the request in flight on B
	a           *apitest.Instance
	admin       *fixture.Agent
	retireFirst bool
	ordinary    int64
	messages    map[int64]string
	sessions    []api.Session
}

func retirementRounds(t *testing.T, rounds int, run func(*testing.T, *retirement)) {
	t.Helper()
	a, b := watchReplicas(t, func(c *config.Config) { c.SessionLease = 2 * time.Minute })
	if a.Env.DB.SQL() == a.Store.SQL() || a.Env.DB.SQL() == b.Store.SQL() {
		t.Fatal("need an independent observer pool")
	}
	admin := fixture.NewAgent(t, a.Env, fixture.WithAdmin())
	// shortcut: 4 rounds on Oracle, where 20 take the package past its
	// 60-minute timeout; raise when a round costs less. The order is forced, so
	// more rounds add no coverage; TestOnRetire_LockOrder covers blocked waiters.
	if a.Env.DB.Dialect().Engine() == dialect.Oracle {
		rounds = min(rounds, 4)
	}
	for i := range rounds {
		t.Run(fmt.Sprintf("round_%02d", i+1), func(t *testing.T) {
			target := fixture.NewAgent(t, b.Env)
			if target.InboxID == 0 {
				t.Fatal("missing live inbox")
			}
			session := openSession(t, b, target, nil, 201)
			r := &retirement{
				receiving: receiving{in: b, agent: target, session: session, channel: target.InboxID},
				a:         a, admin: &admin, retireFirst: i%2 == 0,
				ordinary: fixture.NewChannel(t, b.Env, target), sessions: []api.Session{session},
			}
			witness := b.Env.Unique("witness")
			seq := r.send(t, r.ordinary, map[string]string{"content": witness})
			r.messages = map[int64]string{seq: witness}
			if i == 0 {
				r.checkInbox(t, a, true)
				r.checkInbox(t, b, true)
			}
			run(t, r)
			fixture.AssertRetiredClean(t, b.Env.DB, target.ID, target.Name)
			fixture.AssertDeliveryRetired(t, b.Env.DB, target.ID, len(r.sessions))
			// Check the raw rows in every round. Walk both replicas' pages
			// after the last round of each order to bound ADB time.
			if i >= rounds-2 {
				for _, in := range []*apitest.Instance{a, b} {
					r.checkInbox(t, in, false)
					r.checkSender(t, in)
				}
			}
		})
	}
}

func (r *retirement) retire() raceRequest {
	return raceRequest{in: r.a, actor: r.admin, method: "POST", path: fmt.Sprintf("/v1/identities/%d/retire", r.agent.ID)}
}

func (r *retirement) request(method, path string, body any) raceRequest {
	return raceRequest{in: r.in, actor: &r.agent, method: method, path: path, body: body}
}

func (r *retirement) sessionState(t *testing.T, v api.Session) fixture.RetirementSession {
	t.Helper()
	return fixture.ReadRetirementSession(t, r.in.Env.DB, sessionRowID(t, v))
}

// Never print the whole snapshot: it contains the resume hash.
func checkRetiredSession(t *testing.T, status int, got, want fixture.RetirementSession) {
	t.Helper()
	if !got.Closed.Valid || got != want {
		t.Fatalf("HTTP %d: closed=%t generation=%d/%d pending=%v/%v last_acked=%d/%d next_batch=%d/%d lease_changed=%t", status, got.Closed.Valid, got.Generation, want.Generation, got.Pending, want.Pending, got.LastAcked, want.LastAcked, got.NextBatch, want.NextBatch, got.Lease != want.Lease)
	}
}

// Pin the lease, token, generation and batch counters before retirement.
// Closing clears the pending batch and increments the generation once.
func (r *retirement) close(t *testing.T, commit func() watchAnswer) fixture.RetirementSession {
	t.Helper()
	before := make([]fixture.RetirementSession, len(r.sessions))
	for i, v := range r.sessions {
		before[i] = r.sessionState(t, v)
		if before[i].Closed.Valid {
			t.Fatal("session already closed")
		}
	}
	raw := r.retire().check(t, commit(), 200)
	var id api.Identity
	if json.Unmarshal(raw, &id) != nil || id.Id != r.agent.ID || id.RetiredAt == nil {
		t.Fatal("wrong retirement result")
	}
	var first fixture.RetirementSession
	for i, v := range r.sessions {
		got := r.sessionState(t, v)
		want := before[i]
		want.Generation++
		want.Pending = sql.NullInt64{}
		want.Closed = got.Closed
		checkRetiredSession(t, 200, got, want)
		if i == 0 {
			first = got
		}
	}
	return first
}

// Alternate the two orders. The loser has already authenticated on a
// different listener before the competing transaction can start.
func (r *retirement) race(t *testing.T, q raceRequest, point string, status int, won func([]byte)) {
	t.Helper()
	retire := r.retire()
	if !r.retireFirst {
		finish := retire.pause(t, beforeRetire)
		won(q.check(t, q.run(t.Context()), status))
		r.close(t, finish)
		return
	}
	finish := q.pause(t, point)
	committed := r.close(t, func() watchAnswer { return retire.run(t.Context()) })
	fixture.AssertDeliveryRetired(t, r.in.Env.DB, r.agent.ID, 1)
	got := finish()
	checkRetiredSession(t, got.status, r.sessionState(t, r.session), committed)
	missing := ""
	if q.actor.ID != r.agent.ID {
		missing = missingChannel + "/messages"
	}
	q.refused(t, got, missing)
}

func walkRetirePages(t *testing.T, base string, page func(string) *string) {
	t.Helper()
	path := base
	for range 200 {
		next := page(path)
		if next == nil {
			return
		}
		if *next == "" {
			t.Fatal("empty next cursor")
		}
		path = base + "&cursor=" + url.QueryEscape(*next)
	}
	t.Fatal("pagination did not end")
}

func (r *retirement) checkInbox(t *testing.T, in *apitest.Instance, live bool) {
	t.Helper()
	path := fmt.Sprintf("/v1/channels/%d", r.agent.InboxID)
	for _, suffix := range []string{"", "/messages"} {
		q := raceRequest{in: in, actor: r.admin, method: "GET", path: path + suffix}
		if live {
			// The admin can see the live inbox but only its owner can read it.
			if suffix == "/messages" {
				q.check(t, q.run(t.Context()), 403)
				q.actor = &r.agent
			}
			q.check(t, q.run(t.Context()), 200)
		} else {
			q.refused(t, q.run(t.Context()), missingChannel+suffix)
		}
	}
	found := false
	walkRetirePages(t, "/v1/channels?kind=inbox&limit=200", func(path string) *string {
		var page api.ChannelPage
		if st := in.JSON(t, "GET", path, r.admin, nil, &page); st != 200 {
			t.Fatalf("inbox list: HTTP %d", st)
		}
		for _, ch := range page.Items {
			if ch.Id == r.agent.InboxID {
				found = true
			}
		}
		return page.NextCursor
	})
	if found != live {
		t.Fatalf("inbox listed=%t, want %t", found, live)
	}
}

// Messages carry a numeric sender. Resolve that same id to its retained
// name and verify the retired projection on each replica.
func (r *retirement) checkSender(t *testing.T, in *apitest.Instance) {
	t.Helper()
	var history api.HistoryPage
	path := fmt.Sprintf("/v1/channels/%d/messages", r.ordinary)
	if st := in.JSON(t, "GET", path, r.admin, nil, &history); st != 200 || len(history.Items) != len(r.messages) {
		t.Fatalf("ordinary history: HTTP %d, %d messages, want %d", st, len(history.Items), len(r.messages))
	}
	seen := make(map[int64]bool)
	for _, m := range history.Items {
		content, ok := r.messages[m.Seq]
		if !ok || seen[m.Seq] || m.Sender != r.agent.ID || m.Content == nil || *m.Content != content {
			t.Fatal("ordinary message or sender changed")
		}
		seen[m.Seq] = true
	}
	found := false
	walkRetirePages(t, "/v1/identities?kind=agent&include_retired=true&limit=200", func(path string) *string {
		var page api.IdentityPage
		if st := in.JSON(t, "GET", path, r.admin, nil, &page); st != 200 {
			t.Fatalf("identity list: HTTP %d", st)
		}
		for _, v := range page.Items {
			if v.Id == r.agent.ID {
				if found || v.Name != r.agent.Name || v.RetiredAt == nil || v.Inbox != nil || v.Admin || v.Live {
					t.Fatal("wrong retired sender")
				}
				found = true
			}
		}
		if found {
			return nil
		}
		return page.NextCursor
	})
	if !found {
		t.Fatal("retired sender missing")
	}
}

func TestRule_identity_59_InboxHiddenOnBothReplicas(t *testing.T) {
	retirementRounds(t, 1, func(t *testing.T, r *retirement) {
		r.close(t, func() watchAnswer { return r.retire().run(t.Context()) })
	})
}

func TestRule_identity_58_SubscribeRacesRetire(t *testing.T) {
	retirementRounds(t, 20, func(t *testing.T, r *retirement) {
		r.channel = r.ordinary
		q := r.request("PUT", subPath(r.channel), nil)
		r.race(t, q, "delivery.subscribe.before_lock", 200, func(raw []byte) {
			var sub api.Subscription
			if json.Unmarshal(raw, &sub) != nil || sub.Channel != r.channel {
				t.Fatal("wrong subscription")
			}
			r.position(t) // requires the committed subscription on the observer pool
		})
	})
}

func TestRule_identity_58_ReceiveRacesRetire(t *testing.T) { receiveRetirement(t, false) }
func TestRule_identity_58_AckRacesRetire(t *testing.T)     { receiveRetirement(t, true) }

func receiveRetirement(t *testing.T, ack bool) {
	t.Helper()
	retirementRounds(t, 20, func(t *testing.T, r *retirement) {
		sender := receiving{in: r.a, agent: *r.admin}
		seq := sender.send(t, r.channel, map[string]string{"content": "waiting"})
		var body any
		if ack {
			batch := r.batch(t, nil, seq)
			body = map[string]string{"ack": *batch.BatchToken}
		}
		pos := r.position(t)
		before := r.sessionState(t, r.session)
		if pos.acked.Valid || !pos.seq.Valid || pos.seq.Int64 >= seq || before.Pending.Valid != ack || before.LastAcked != 0 {
			t.Fatalf("initial cursor=%v, mark=%v, seq=%d, pending=%v, last_acked=%d, ack=%t", pos.seq, pos.acked, seq, before.Pending, before.LastAcked, ack)
		}
		q := r.request("POST", r.path(), body)
		r.race(t, q, "delivery.receive.before_lock", 200, func(raw []byte) {
			var b api.Batch
			if json.Unmarshal(raw, &b) != nil || b.Messages == nil {
				t.Fatal("missing messages")
			}
			now := r.sessionState(t, r.session)
			current := r.position(t)
			if ack {
				want := sql.NullInt64{Int64: seq, Valid: true}
				if len(b.Messages) != 0 || b.BatchToken != nil || now.Pending.Valid || now.LastAcked != before.Pending.Int64 || current.acked != want || current.seq != want {
					t.Fatalf("ack HTTP 200: cursor=%v mark=%v want=%d pending=%v last_acked=%d want=%d messages=%d", current.seq, current.acked, seq, now.Pending, now.LastAcked, before.Pending.Int64, len(b.Messages))
				}
			} else if len(b.Messages) != 1 || b.Messages[0].Seq != seq || b.BatchToken == nil || *b.BatchToken == "" || !now.Pending.Valid || now.LastAcked != 0 || current.acked.Valid {
				t.Fatalf("receive HTTP 200: messages=%d want seq=%d pending=%v last_acked=%d mark=%v", len(b.Messages), seq, now.Pending, now.LastAcked, current.acked)
			}
		})
		// Retirement deletes the subscription. last_acked_batch survives in
		// the session tombstone, unlike acked_seq and the cursor.
		want := before.LastAcked
		if ack && !r.retireFirst {
			want = before.Pending.Int64
		}
		if got := r.sessionState(t, r.session).LastAcked; got != want {
			t.Fatalf("retired last_acked=%d, want %d", got, want)
		}
	})
}

func TestRule_identity_58_ResumeRacesRetire(t *testing.T) { openRetirement(t, true) }
func TestRule_identity_58_OpenRacesRetire(t *testing.T)   { openRetirement(t, false) }

func openRetirement(t *testing.T, resume bool) {
	t.Helper()
	retirementRounds(t, 20, func(t *testing.T, r *retirement) {
		var body any
		want := 201
		if resume {
			body = map[string]string{"resume_token": r.session.ResumeToken}
			want = 200
		}
		q := r.request("POST", sessionsPath, body)
		r.race(t, q, "delivery.open.before_lock", want, func(raw []byte) {
			var v api.Session
			if json.Unmarshal(raw, &v) != nil || v.Resumed != resume || (v.Id == r.session.Id) != resume || v.ResumeToken == r.session.ResumeToken || !credential.WellFormed(credential.ResumeToken, v.ResumeToken) || credential.Hash(v.ResumeToken) != r.sessionState(t, v).ResumeHash {
				t.Fatalf("open HTTP %d: resumed=%t same_session=%t want=%t", want, v.Resumed, v.Id == r.session.Id, resume)
			}
			if !resume {
				r.sessions = append(r.sessions, v)
			}
		})
	})
}

func TestRule_api_72_TouchRacesRetire(t *testing.T) {
	retirementRounds(t, 20, func(t *testing.T, r *retirement) {
		setAPILease(t, r.in, r.session, 30*time.Second)
		old := readAPILease(t, r.in, r.session)
		q := r.request("POST", sessionsPath+"/"+r.session.Id+"/touch", nil)
		r.race(t, q, "delivery.touch.before_lock", 200, func(raw []byte) {
			var v api.SessionLease
			lease := readAPILease(t, r.in, r.session)
			if json.Unmarshal(raw, &v) != nil || !time.Time(v.LeaseExpiresAt).Equal(lease) || !lease.After(old) {
				t.Fatalf("touch HTTP 200: extended=%t matches_db=%t", lease.After(old), time.Time(v.LeaseExpiresAt).Equal(lease))
			}
		})
	})
}

func TestRule_api_72_CreateChannelRacesRetire(t *testing.T) {
	retirementRounds(t, 20, func(t *testing.T, r *retirement) {
		name := "general/" + r.in.Env.Unique("retire")
		q := r.request("POST", "/v1/channels", map[string]string{"name": name, "kind": "chat"})
		var created api.Channel
		checkRows := func() {
			t.Helper()
			db := r.in.Env.DB
			var n int
			want := 0
			if !r.retireFirst {
				want = 1
			}
			if err := db.SQL().QueryRowContext(t.Context(), "SELECT count(*) FROM channels WHERE name="+db.Dialect().Placeholder(1), name).Scan(&n); err != nil || n != want {
				t.Fatalf("created channels=%d, want %d: %v", n, want, db.Describe("count channels", err))
			}
		}

		r.race(t, q, "chat.create_channel.before_lock", 201, func(raw []byte) {
			if json.Unmarshal(raw, &created) != nil || created.Id <= 0 || created.Name != name {
				t.Fatal("missing created channel")
			}
			checkRows()
		})
		checkRows()
		if !r.retireFirst {
			for _, in := range []*apitest.Instance{r.a, r.in} {
				var ch api.Channel
				path := fmt.Sprintf("/v1/channels/%d", created.Id)
				if st := in.JSON(t, "GET", path, r.admin, nil, &ch); st != 200 || ch.Id != created.Id || ch.Name != name || ch.Creator == nil || *ch.Creator != r.agent.ID {
					t.Fatal("created channel or creator did not survive retirement")
				}
			}
		}
	})
}

func TestRule_api_72_SendRacesSenderRetire(t *testing.T) { sendRetirement(t, false) }
func TestRule_api_72_InboxSendRacesRetire(t *testing.T)  { sendRetirement(t, true) }

func sendRetirement(t *testing.T, inbox bool) {
	t.Helper()
	retirementRounds(t, 20, func(t *testing.T, r *retirement) {
		channel, actor := r.ordinary, &r.agent
		if inbox {
			channel, actor = r.agent.InboxID, r.admin
		}
		content := r.in.Env.Unique("race")
		q := r.request("POST", fmt.Sprintf("/v1/channels/%d/messages", channel), map[string]string{"content": content})
		q.actor = actor
		var sent api.SendResult
		checkRows := func() {
			t.Helper()
			db := r.in.Env.DB
			p := db.Dialect().Placeholder
			var count int
			var last sql.NullInt64
			// Each channel is fresh. Only the ordinary one already has a witness.
			want := 0
			if !inbox {
				want++
			}
			if !r.retireFirst {
				want++
			}
			query := "SELECT COUNT(*),MAX(seq) FROM messages WHERE channel_id=" + p(1) + " AND sender_id=" + p(2)
			if err := db.SQL().QueryRowContext(t.Context(), query, channel, actor.ID).Scan(&count, &last); err != nil || count != want || !r.retireFirst && last.Int64 != sent.Seq {
				t.Fatalf("message rows=%d, want %d or wrong seq: %v", count, want, db.Describe("count messages", err))
			}
		}
		r.race(t, q, "chat.send.before_lock", 201, func(raw []byte) {
			if json.Unmarshal(raw, &sent) != nil || sent.Seq <= 0 {
				t.Fatal("missing sent seq")
			}
			checkRows()
			if !inbox {
				r.messages[sent.Seq] = content
			}
		})
		checkRows()
	})
}

func TestRule_api_72_ArmWatchRacesRetire(t *testing.T) {
	retirementRounds(t, 20, func(t *testing.T, r *retirement) {
		if !r.retireFirst {
			r.held(t, false)
			return
		}
		q := r.watchRequest()
		r.race(t, q, "delivery.watch.before_arm", 200, func([]byte) { t.Fatal("unexpected successful arm") })
		if !r.in.WatchIdle() {
			t.Fatal("failed arm kept its reservation")
		}
	})
}

func TestRule_identity_58_HeldWatchEndsReplaced(t *testing.T) {
	retirementRounds(t, 20, func(t *testing.T, r *retirement) { r.held(t, true) })
}

func (r *retirement) watchRequest() raceRequest {
	return r.request("GET", sessionsPath+"/"+r.session.Id+"/watch?timeout=30", nil)
}

func (r *retirement) held(t *testing.T, timed bool) {
	t.Helper()
	r.channel = r.subscribe(t)
	retire := r.retire()
	var finish func() watchAnswer
	if !timed {
		finish = retire.pause(t, beforeRetire)
	}
	arrived, release := hook.Pause(t, "delivery.watch.held")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	done := make(chan observedWatch, 1)
	var wg sync.WaitGroup
	defer func() { release(); cancel(); wg.Wait() }()
	wg.Go(func() { r.observe(ctx, "timeout=30", done) })
	select {
	case <-arrived:
	case a := <-done:
		t.Fatalf("watch returned HTTP %d before registration", a.status)
	case <-ctx.Done():
		t.Fatal("watch did not arm")
	}
	release()
	if timed {
		// The store only marks the last statement before COMMIT for keyed writes.
		retire.key = r.in.Env.Unique("retire")
		finish = retire.pause(t, "idempotency.before_commit")
	}
	var start time.Time
	committed := r.close(t, func() watchAnswer {
		select {
		case a := <-done:
			t.Fatalf("watch returned HTTP %d before retirement", a.status)
		default:
		}
		start = time.Now()
		return finish()
	})
	got := <-done
	got.checkReplaced(t, r.receiving)
	apitest.CheckReplaced(t, got.status, got.raw)
	if timed {
		elapsed := got.at.Sub(start)
		t.Logf("retire held watch elapsed=%v", elapsed)
		if elapsed < 0 || elapsed > 30*time.Second {
			t.Fatalf("retirement to replaced took %v", elapsed)
		}
	}
	if !r.in.WatchIdle() {
		t.Fatal("retirement left a registered watch")
	}
	sender := receiving{in: r.a, agent: *r.admin}
	sender.send(t, r.channel, map[string]string{"content": "after retirement"})
	q := r.watchRequest()
	q.refused(t, q.run(t.Context()), "")
	if !r.in.WatchIdle() {
		t.Fatal("later send or retry revived the watch")
	}
	checkRetiredSession(t, got.status, r.sessionState(t, r.session), committed)
}
