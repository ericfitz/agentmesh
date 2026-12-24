//go:build apitest

package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

type receiving struct {
	in      *apitest.Instance
	agent   fixture.Agent
	session api.Session
	channel int64
}

func receivingSession(t *testing.T) receiving {
	t.Helper()
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	r := receiving{in: in, agent: a, session: openSession(t, in, a, nil, 201)}
	r.channel = r.subscribe(t)
	return r
}

func (r receiving) subscribe(t *testing.T) int64 {
	t.Helper()
	id := fixture.NewChannel(t, r.in.Env, r.agent)
	if status, _ := r.in.Do(t, "PUT", subPath(id), &r.agent, nil); status != 200 {
		t.Fatalf("subscribe: HTTP %d", status)
	}
	return id
}

func (r receiving) path() string { return sessionsPath + "/" + r.session.Id + "/receive" }

func (r receiving) send(t *testing.T, ch int64, body any, headers ...string) int64 {
	t.Helper()
	status, raw := r.in.Do(t, "POST", fmt.Sprintf("/v1/channels/%d/messages", ch), &r.agent, body, headers...)
	var res api.SendResult
	if status != 201 || json.Unmarshal(raw, &res) != nil || res.Seq < 1 {
		t.Fatalf("send: HTTP %d or missing seq", status)
	}
	return res.Seq
}

func (r receiving) refused(t *testing.T, body any, code problem.Code) {
	t.Helper()
	status, raw := r.in.Do(t, "POST", r.path(), &r.agent, body)
	expectSubProblem(t, r.in, status, raw, problem.Status(code), string(code))
}

func (r receiving) batch(t *testing.T, body any, seqs ...int64) api.Batch {
	t.Helper()
	var b api.Batch
	if st := r.in.JSON(t, "POST", r.path(), &r.agent, body, &b); st != 200 || b.Messages == nil {
		t.Fatalf("receive HTTP %d, missing messages array %t", st, b.Messages == nil)
	}
	var got []int64
	for _, m := range b.Messages {
		got = append(got, m.Seq)
	}
	if !slices.Equal(got, seqs) {
		t.Fatalf("receive seqs %v, want %v", got, seqs)
	}
	if (len(got) > 0 && b.BatchToken == nil) || (b.BatchToken != nil && *b.BatchToken == "") {
		t.Fatal("missing or empty batch token")
	}
	if b.Gaps != nil && len(*b.Gaps) == 0 {
		t.Fatal("empty gaps must be absent")
	}
	return b
}

func TestRule_access_15_ReceiveFilter(t *testing.T) {
	r := receivingSession(t)
	in := r.in
	outsider := fixture.NewAgent(t, in.Env)
	invisible := fixture.NewChannel(t, in.Env, outsider, []access.Entry{}...)
	visible := fixture.NewChannel(t, in.Env, outsider)
	a := r.send(t, r.channel, map[string]string{"content": "waiting"})
	p := func(ids ...int64) map[string]any { return map[string]any{"channels": ids} }
	setAPILease(t, in, r.session, 10*time.Second)
	before := readAPILease(t, in, r.session)
	for _, ids := range [][]int64{{r.channel, invisible}, {9007199254740991}} {
		r.refused(t, p(ids...), problem.NotFound)
	}
	if !readAPILease(t, in, r.session).Equal(before) {
		t.Fatal("invalid filter renewed lease")
	}
	// A visible channel needs no subscription to name it. Conversely, the
	// existing subscription lets this caller name an invisible channel.
	if idle := r.batch(t, p(visible)); idle.BatchToken != nil {
		t.Fatal("unsubscribed filter created a batch")
	}
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, r.channel, nil); err != nil {
		t.Fatal(err)
	}
	if idle := r.batch(t, nil); idle.BatchToken != nil || idle.Gaps != nil {
		t.Fatal("unfiltered hand-out after read was revoked")
	}
	if idle := r.batch(t, p(r.channel)); idle.BatchToken != nil || idle.Gaps != nil {
		t.Fatal("filtered subscription bypassed read")
	}
	read, err := channels.CreationEntry(r.agent.ID, "", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, r.channel, []access.Entry{read}); err != nil {
		t.Fatal(err)
	}
	r.batch(t, p(r.channel), a)

	sid := fixture.NewScope(t, in.Env, in.Env.Unique("scope"))
	scoped := fixture.NewAgent(t, in.Env, fixture.WithScope(sid))
	v := openSession(t, in, scoped, nil, 201)
	receiving{in: in, agent: scoped, session: v}.refused(t, p(visible), problem.NotFound)
}

func TestReceive_InputValidation(t *testing.T) {
	r := receivingSession(t)
	in, a, path := r.in, r.agent, r.path()
	seq := r.send(t, r.channel, map[string]string{"content": "waiting"})
	pending := *r.batch(t, nil, seq).BatchToken
	position := r.position(t)
	setAPILease(t, in, r.session, 10*time.Second)
	before := readAPILease(t, in, r.session)
	many := make([]int64, 101)
	for i := range many {
		many[i] = int64(i + 1)
	}
	for _, body := range []any{
		map[string]int{"count": 0}, map[string]int{"count": -1}, map[string]int{"count": 101},
		map[string][]int64{"channels": {1, 1}}, map[string][]int64{"channels": many},
	} {
		status, raw := in.Do(t, "POST", path, &a, body)
		expectSubProblem(t, in, status, raw, 400, "validation")
	}
	status, raw := in.Do(t, "POST", path, &a, nil, "Idempotency-Key", "678bcada-bf49-480f-8dba-79008a349aa8")
	expectSubProblem(t, in, status, raw, 400, "validation")
	// Input validation cannot log a session. A syntactically valid but
	// unissued ack reaches the handler's session decision before refusal.
	overlong := `{"ack":"` + strings.Repeat("x", 257) + `"}`
	for n, tc := range []struct {
		body    string
		want    int
		code    string
		session bool
	}{
		{`{"bad_member":true}`, 400, "validation", false},
		{`{"count":`, 400, "validation", false},
		{`{"exclude_origin_system":"other"}`, 501, "not_implemented", false},
		{overlong, 400, "validation", false},
		{`{"ack":"bad-token"}`, 400, "validation", true},
	} {
		rid := fmt.Sprintf("da000003-0000-4000-8000-%012d", n)
		status, raw := in.Do(t, "POST", path, &a, tc.body, "X-Request-Id", rid)
		expectSubProblem(t, in, status, raw, tc.want, tc.code)
		if tc.body == overlong {
			_, _, fields := in.Problem(t, raw)
			if len(fields) != 1 || fields[0]["member"] != "ack" {
				t.Fatal("overlong acknowledgement must name ack")
			}
		}
		if tc.want == 501 && !bytes.Contains(raw, []byte("exclude_origin_system")) {
			t.Fatal("unsupported input missing from problem")
		}
		line := sessionAccessLine(t, in.LogText(), rid)
		session, ok := line["session"]
		_, channel := line["channel"]
		if channel || ok != tc.session || (ok && session != r.session.Id) || line["status"] != float64(tc.want) || line["operation"] != "receive" || line["path"] != "/v1/sessions/{session_id}/receive" {
			t.Fatalf("wrong receive log context for input %d", n)
		}
	}
	if !readAPILease(t, in, r.session).Equal(before) || r.position(t) != position {
		t.Fatal("invalid input changed lease, cursor or acknowledgement")
	}
	if *r.batch(t, nil, seq).BatchToken != pending {
		t.Fatal("invalid input changed the pending batch")
	}
}

func TestReceive_OwnStateAndBounds(t *testing.T) {
	r := receivingSession(t)
	in := r.in
	other := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	setAPILease(t, in, r.session, -time.Minute)
	otherRequest := r
	otherRequest.agent = other
	otherRequest.refused(t, nil, problem.NotFound)
	r.refused(t, nil, problem.SessionLapsed)
	setAPILease(t, in, r.session, time.Minute)
	if idle := r.batch(t, nil); idle.BatchToken != nil || idle.Gaps != nil {
		t.Fatal("idle response has token or gaps")
	}
	if status, _ := in.Do(t, "DELETE", sessionsPath+"/"+r.session.Id, &r.agent, nil); status != 204 {
		t.Fatalf("close: HTTP %d", status)
	}
	r.refused(t, nil, problem.NotFound)
}

func TestReceive_AckAndProjection(t *testing.T) {
	r := receivingSession(t)
	own := r.send(t, r.channel, map[string]any{"content": "mine", "subject": "topic", "metadata": map[string]string{"branch": "main"}}, "Agentmesh-Session", r.session.Id)
	reply := r.send(t, r.channel, map[string]any{"content": "reply", "reply_to": own})
	first := r.batch(t, map[string]any{"include_own": true, "count": 1}, own)
	m := first.Messages[0]
	if m.Channel != r.channel || m.Sender != r.agent.ID || m.SenderKind != api.DeliveredMessageSenderKindAgent || m.Type != api.DeliveredMessageTypeChat || time.Time(m.CreatedAt).IsZero() || m.Redacted || m.ThreadRoot != own || m.ReplyTo != nil ||
		m.Content == nil || *m.Content != "mine" || m.Subject == nil || *m.Subject != "topic" || m.Metadata == nil || (*m.Metadata)["branch"] != "main" || m.Session == nil || *m.Session != r.session.Id || m.DisplayName == nil || *m.DisplayName != r.session.DisplayName {
		t.Fatal("wrong message projection")
	}
	setAPILease(t, r.in, r.session, 10*time.Second)
	before := readAPILease(t, r.in, r.session)
	status, raw := r.in.Do(t, "POST", r.path(), &r.agent, map[string]string{"ack": "bad-token"})
	expectSubProblem(t, r.in, status, raw, 400, "validation")
	_, _, fields := r.in.Problem(t, raw)
	if len(fields) != 1 || fields[0]["member"] != "ack" || !readAPILease(t, r.in, r.session).Equal(before) {
		t.Fatal("invalid ack must name ack and leave the lease untouched")
	}
	again := r.batch(t, nil, own)
	if *again.BatchToken != *first.BatchToken {
		t.Fatal("invalid ack changed pending batch")
	}
	ack := map[string]string{"ack": *first.BatchToken}
	next := r.batch(t, ack, reply)
	m = next.Messages[0]
	if *first.BatchToken == *next.BatchToken || m.ReplyTo == nil || *m.ReplyTo != own || m.ThreadRoot != own || m.Session != nil || m.DisplayName != nil || m.Subject != nil || m.Metadata != nil {
		t.Fatal("wrong reply or reused batch token")
	}
	if repeated := r.batch(t, ack, reply); *repeated.BatchToken != *next.BatchToken {
		t.Fatal("old ack advanced twice")
	}
	if idle := r.batch(t, map[string]string{"ack": *next.BatchToken}); idle.BatchToken != nil {
		t.Fatal("expected exhausted batch")
	}
}

// CATS cannot supply a batch issued to this session. Exercise both string
// boundaries and real tokens here, including one from another identity.
func TestReceive_UnissuedAck(t *testing.T) {
	r := receivingSession(t)
	same := r
	same.session = openSession(t, r.in, r.agent, nil, 201)
	other := receiving{in: r.in, agent: fixture.NewAgent(t, r.in.Env)}
	other.session = openSession(t, r.in, other.agent, nil, 201)
	other.channel = other.subscribe(t)
	seq := r.send(t, r.channel, map[string]string{"content": "waiting"})
	foreignSeq := other.send(t, other.channel, map[string]string{"content": "other"})
	first := *r.batch(t, nil, seq).BatchToken
	if first != "b_"+r.session.Id+".1" {
		t.Fatal("expected the first pending batch")
	}
	position := r.position(t)
	if !position.seq.Valid {
		t.Fatal("missing cursor")
	}
	// Hold the request ID fixed so the entire problem must be identical.
	const requestID = "da000004-0000-4000-8000-000000000001"
	var problemBody []byte
	for _, tc := range []struct{ name, ack string }{
		{"min_length", "x"},
		{"max_length", strings.Repeat("x", 256)},
		{"future", "b_" + r.session.Id + ".2"},
		{"other_session", *same.batch(t, nil, seq).BatchToken},
		{"other_identity", *other.batch(t, nil, foreignSeq).BatchToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setAPILease(t, r.in, r.session, 10*time.Second)
			before := readAPILease(t, r.in, r.session)
			status, raw := r.in.Do(t, "POST", r.path(), &r.agent, map[string]string{"ack": tc.ack}, "X-Request-Id", requestID)
			expectSubProblem(t, r.in, status, raw, 400, "validation")
			_, _, fields := r.in.Problem(t, raw)
			if len(fields) != 1 || fields[0]["member"] != "ack" {
				t.Fatal("invalid acknowledgement must name ack")
			}
			if problemBody == nil {
				problemBody = raw
			} else if !bytes.Equal(raw, problemBody) {
				t.Fatal("ack refusal disclosed a difference between tokens")
			}
			if !readAPILease(t, r.in, r.session).Equal(before) || r.position(t) != position {
				t.Fatal("invalid ack changed lease, cursor or acknowledgement")
			}
			// An empty optional ack is absent (api-04). Replay only after
			// checking the lease, since successful receives renew it.
			if got := r.batch(t, map[string]string{"ack": ""}, seq); *got.BatchToken != first {
				t.Fatal("pending batch changed after refused or empty ack")
			}
		})
	}
}

func TestReceive_PendingBatchSurvivesRestart(t *testing.T) {
	var r receiving
	var seq int64
	var token string
	if !t.Run("before", func(t *testing.T) {
		r = receivingSession(t)
		seq = r.send(t, r.channel, map[string]string{"content": "restart"})
		token = *r.batch(t, nil, seq).BatchToken
	}) {
		return
	}
	// The prior instance and its pool have stopped.
	r.in = apitest.StartReal(t)
	resumed := openSession(t, r.in, r.agent, map[string]string{"resume_token": r.session.ResumeToken}, 200)
	if resumed.Id != r.session.Id {
		t.Fatal("resume created a new session")
	}
	r.session = resumed
	if b := r.batch(t, nil, seq); *b.BatchToken != token {
		t.Fatal("restart replaced batch token")
	}
	if b := r.batch(t, map[string]string{"ack": token}); b.BatchToken != nil {
		t.Fatal("batch survived its acknowledgement")
	}
}

func TestReceive_AfterCallerRetired(t *testing.T) {
	r := receivingSession(t)
	r.refusedAfterCheck(t, nil, problem.Unauthenticated, func() {
		db := r.in.Env.DB
		d := db.Dialect()
		if _, e := db.SQL().ExecContext(t.Context(), "UPDATE identities SET retired_at="+d.Now()+" WHERE id="+d.Placeholder(1), r.agent.ID); e != nil {
			t.Fatal(db.Describe("test: retire", e))
		}
	})
}

func TestReceive_FilterHiddenBeforeLock(t *testing.T) {
	r := receivingSession(t)
	owner := fixture.NewAgent(t, r.in.Env)
	visible := fixture.NewChannel(t, r.in.Env, owner)
	body := map[string]any{"channels": []int64{r.channel, visible}}
	r.refusedAfterCheck(t, body, problem.NotFound, func() {
		if err := channels.SetACLForTest(t.Context(), r.in.Env.DB, visible, nil); err != nil {
			t.Fatal(err)
		}
	})
}

func TestReceive_ClosedBeforeLock(t *testing.T) {
	r := receivingSession(t)
	r.refusedAfterCheck(t, nil, problem.NotFound, func() {
		if st, _ := r.in.Do(t, "DELETE", sessionsPath+"/"+r.session.Id, &r.agent, nil); st != 204 {
			t.Fatalf("close HTTP %d", st)
		}
		if r.position(t).seq.Valid {
			t.Fatal("closed session still has a cursor")
		}
	})
}

func TestReceive_LapsedBeforeLock(t *testing.T) {
	r := receivingSession(t)
	r.refusedAfterCheck(t, nil, problem.SessionLapsed, func() {
		setAPILease(t, r.in, r.session, -time.Minute)
		if !r.position(t).seq.Valid {
			t.Fatal("lapse removed the cursor")
		}
	})
}

func (r receiving) refusedAfterCheck(t *testing.T, body any, code problem.Code, change func()) {
	t.Helper()
	r.send(t, r.channel, map[string]string{"content": "waiting"})
	setAPILease(t, r.in, r.session, 10*time.Second)
	reached, release := hook.Pause(t, "delivery.receive.before_lock")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	done := make(chan struct{})
	var status int
	var raw []byte
	var err error
	go func() {
		defer close(done)
		status, raw, err = r.in.TryDo(ctx, "POST", r.path(), &r.agent, body)
	}()
	defer func() {
		release()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("failed to drain receive")
		}
	}()
	select {
	case <-reached:
	case <-done:
		t.Fatalf("ended before caller lock, HTTP %d", status)
	case <-ctx.Done():
		t.Fatal("receive never reached caller lock")
	}
	db := r.in.Env.DB
	d := db.Dialect()
	change()
	before := readAPILease(t, r.in, r.session)
	position := r.position(t)
	release()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("receive did not finish")
	}
	if err != nil {
		t.Fatal("receive transport failed")
	}
	expectSubProblem(t, r.in, status, raw, problem.Status(code), string(code))
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || string(fields["retryable"]) != "false" {
		t.Fatal("refused receive must include retryable=false")
	}
	if fields["messages"] != nil || fields["gaps"] != nil || fields["batch_token"] != nil {
		t.Fatal("refused receive returned batch data")
	}
	if !readAPILease(t, r.in, r.session).Equal(before) || r.position(t) != position {
		t.Fatal("refused receive changed lease, cursor or acknowledgement")
	}
	for _, q := range []string{"SELECT COUNT(*) FROM batch_items WHERE session_id=", "SELECT COUNT(*) FROM batch_channels WHERE session_id=", "SELECT COUNT(*) FROM sessions WHERE pending_batch_no IS NOT NULL AND id="} {
		var n int
		if e := db.SQL().QueryRowContext(t.Context(), q+d.Placeholder(1), sessionRowID(t, r.session)).Scan(&n); e != nil || n != 0 {
			t.Fatalf("pending after refused receive: count=%d err=%v", n, e)
		}
	}
}

// An admin whose only read grant comes from the admins group loses it before
// LockCaller: receive must use the locked principal, so the pending batch
// replays empty and its acknowledgment moves nothing (delivery-24, delivery-27).
func TestReceive_AfterCallerDemoted(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	sender := fixture.NewAgent(t, in.Env)
	adminsRead, err := channels.CreationEntry(0, "admins", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	senderWrite, err := channels.CreationEntry(sender.ID, "", []string{"read", "write"})
	if err != nil {
		t.Fatal(err)
	}
	r := receiving{in: in, agent: a, channel: fixture.NewChannel(t, in.Env, a, adminsRead, senderWrite)}
	if status, _ := in.Do(t, "PUT", subPath(r.channel), &a, nil); status != 200 {
		t.Fatalf("subscribe: HTTP %d", status)
	}
	other := r
	other.agent = sender
	other.send(t, r.channel, map[string]string{"content": "before session"})
	r.session = openSession(t, in, a, map[string]string{"backlog": "none"}, 201)
	seq := other.send(t, r.channel, map[string]string{"content": "waiting"})
	first := r.batch(t, nil, seq)
	if first.Gaps == nil || len(*first.Gaps) != 1 {
		t.Fatal("missing gap before demotion")
	}
	before := r.position(t)
	if !before.seq.Valid || !before.gap.Valid {
		t.Fatal("missing pending position")
	}

	reached, release := hook.Pause(t, "delivery.receive.before_lock")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", in.URL+r.path(), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	type answer struct {
		status int
		header http.Header
		raw    []byte
		err    error
	}
	done := make(chan answer, 1)
	go func() {
		resp, err := in.Client.Do(req)
		if err != nil {
			done <- answer{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		done <- answer{resp.StatusCode, resp.Header, raw, err}
	}()
	defer release()
	select {
	case <-reached:
	case <-ctx.Done():
		t.Fatal("receive never reached caller lock")
	}
	d := in.Env.DB.Dialect()
	if _, err := in.Env.DB.SQL().ExecContext(ctx, "UPDATE identities SET admin="+d.Placeholder(1)+" WHERE id="+d.Placeholder(2), d.Bool(false), a.ID); err != nil {
		t.Fatal(err)
	}
	release()
	got := <-done
	if got.err != nil {
		t.Fatal("receive transport failed")
	}
	var again api.Batch
	if got.status != 200 || json.Unmarshal(got.raw, &again) != nil || again.Messages == nil {
		t.Fatalf("demoted receive: HTTP %d %s", got.status, apitest.Redact(got.raw))
	}
	if len(again.Messages) != 0 || again.Gaps != nil || again.BatchToken == nil || *again.BatchToken != *first.BatchToken {
		t.Fatalf("demoted receive: %d messages, gaps %t, same token %t, want 0, false, true",
			len(again.Messages), again.Gaps != nil, again.BatchToken != nil && *again.BatchToken == *first.BatchToken)
	}
	names := slices.Sorted(maps.Keys(got.header))
	if !slices.Equal(names, []string{"Cache-Control", "Content-Length", "Content-Type", "Date", "X-Request-Id"}) ||
		got.header.Get("Cache-Control") != "no-store" || got.header.Get("Content-Type") != "application/json" {
		t.Fatalf("demoted receive: headers %v", got.header)
	}
	if r.position(t) != before {
		t.Fatal("demoted receive moved the cursor, gap or acknowledgement")
	}
	idle := r.batch(t, map[string]string{"ack": *first.BatchToken})
	if idle.BatchToken != nil || idle.Gaps != nil || r.position(t) != before {
		t.Fatal("acknowledgement of an unreadable channel returned data or advanced")
	}
}
