//go:build apitest

package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/messages"
)

func messagesURL(id int64) string { return channelURL(id) + "/messages" }

func messageSetup(t *testing.T, mods ...func(*config.Config)) (*apitest.Instance, fixture.Agent, int64) {
	t.Helper()
	in := apitest.StartReal(t, mods...)
	a := fixture.NewAgent(t, in.Env)
	return in, a, fixture.NewChannel(t, in.Env, a)
}

func send(t *testing.T, in *apitest.Instance, a fixture.Agent, ch int64, body map[string]any, hdr ...string) api.SendResult {
	t.Helper()
	var out api.SendResult
	if status := in.JSON(t, "POST", messagesURL(ch), &a, body, &out, hdr...); status != 201 || out.Seq <= 0 || time.Time(out.CreatedAt).IsZero() {
		t.Fatalf("send %d %+v", status, out)
	}
	return out
}

func history(t *testing.T, in *apitest.Instance, a fixture.Agent, ch int64, query string) api.HistoryPage {
	t.Helper()
	var out api.HistoryPage
	if status := in.JSON(t, "GET", messagesURL(ch)+query, &a, nil, &out); status != 200 || out.Items == nil {
		t.Fatalf("history %d %+v", status, out)
	}
	return out
}

func TestRule_message_20_Send(t *testing.T) {
	in, a, ch := messageSetup(t)
	large := strings.Repeat("é", 32768)
	r := send(t, in, a, ch, map[string]any{"content": large})
	if r.ThreadRoot == nil || *r.ThreadRoot != r.Seq {
		t.Fatalf("root %+v", r)
	}
	status, raw := in.Do(t, "POST", messagesURL(ch), &a, map[string]any{"content": large + "!"})
	wantProblem(t, in, status, raw, 400, "validation")
	h := history(t, in, a, ch, "")
	if len(h.Items) != 1 || h.Items[0].Content == nil || *h.Items[0].Content != large {
		t.Fatal("wrong stored content")
	}
}

func TestRule_message_04_ServerSetFields(t *testing.T) {
	in, a, ch := messageSetup(t)
	for k, v := range map[string]any{"sender": a.ID, "created_at": "2026-01-01T00:00:00.000Z"} {
		status, raw := in.Do(t, "POST", messagesURL(ch), &a, map[string]any{"content": "x", k: v})
		wantProblem(t, in, status, raw, 400, "validation")
	}
	r := send(t, in, a, ch, map[string]any{"content": "hello"})
	h := history(t, in, a, ch, "")
	if len(h.Items) != 1 {
		t.Fatalf("history %+v", h)
	}
	m := h.Items[0]
	if m.Seq != r.Seq || !time.Time(m.CreatedAt).Equal(time.Time(r.CreatedAt)) || m.Sender != a.ID || m.SenderKind != "agent" || m.Session != nil || m.DisplayName != nil || m.Type != "chat" || m.Channel != ch {
		t.Fatalf("history %+v, send %+v", m, r)
	}
}

func TestRule_message_11_TypeRefused(t *testing.T) {
	in, a, ch := messageSetup(t)
	status, raw := in.Do(t, "POST", messagesURL(ch), &a, map[string]any{"content": "x", "type": "chat"})
	wantProblem(t, in, status, raw, 400, "validation")
}

func TestRule_message_23_SubjectOptional(t *testing.T) {
	in, a, ch := messageSetup(t)
	send(t, in, a, ch, map[string]any{"content": "x"})
	status, raw := in.Do(t, "GET", messagesURL(ch), &a, nil)
	var result struct{ Items []map[string]any }
	if err := json.Unmarshal(raw, &result); err != nil || status != 200 || len(result.Items) != 1 {
		t.Fatalf("history %d %s", status, raw)
	}
	if _, ok := result.Items[0]["subject"]; ok {
		t.Fatalf("unexpected subject %s", raw)
	}
}

func messageGrant(t *testing.T, a fixture.Agent, perms ...string) access.Entry {
	t.Helper()
	e, err := channels.CreationEntry(a.ID, "", perms)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func refusedMessage(t *testing.T, in *apitest.Instance, a fixture.Agent, ch int64, method, permission string) {
	t.Helper()
	var body any
	if method == "POST" {
		body = map[string]any{"content": "refused"}
	}
	status, raw := in.Do(t, method, messagesURL(ch), &a, body)
	if permission == "" {
		wantProblem(t, in, status, raw, 404, "not_found")
		return
	}
	wantProblem(t, in, status, raw, 403, "forbidden")
	var prob struct{ Detail string }
	if err := json.Unmarshal(raw, &prob); err != nil || !strings.Contains(prob.Detail, permission) {
		t.Fatalf("missing %s: %s", permission, raw)
	}
}

func TestRule_access_14_SendAndHistory(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	b := fixture.NewAgent(t, in.Env)
	ch := fixture.NewChannel(t, in.Env, a, messageGrant(t, a, "read"))
	refusedMessage(t, in, a, ch, "POST", "write")
	refusedMessage(t, in, b, ch, "GET", "")
	refusedMessage(t, in, b, ch, "POST", "")
}

func TestRule_access_10_ReadAndWrite(t *testing.T) {
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	ch := fixture.NewChannel(t, in.Env, a, messageGrant(t, a, "read"), messageGrant(t, b, "write"))
	refusedMessage(t, in, a, ch, "POST", "write")
	refusedMessage(t, in, b, ch, "GET", "read")
	r := send(t, in, b, ch, map[string]any{"content": "write only"})
	if r.ThreadRoot != nil {
		t.Fatal("root leaked without read")
	}
	h := history(t, in, a, ch, "")
	if len(h.Items) != 1 || h.Items[0].Seq != r.Seq {
		t.Fatalf("history %+v", h)
	}
}

func TestRule_access_11_AdminHoldsNothing(t *testing.T) {
	in := apitest.StartReal(t)
	a, admin := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	ch := fixture.NewChannel(t, in.Env, a, messageGrant(t, a, "read", "write"))
	channelGet(t, in, admin, ch)
	refusedMessage(t, in, admin, ch, "POST", "write")
	refusedMessage(t, in, admin, ch, "GET", "read")
}

func TestRule_access_22_ScopedSendToInbox(t *testing.T) {
	in := apitest.StartReal(t)
	scope := fixture.NewScope(t, in.Env, in.Env.Unique("scope"))
	a := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	peer := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	other := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, in.Env.Unique("scope"))))
	for _, owner := range []fixture.Agent{admin, peer} {
		r := send(t, in, a, owner.InboxID, map[string]any{"content": "hi"})
		if r.ThreadRoot != nil {
			t.Fatal("root leaked to inbox writer")
		}
		// Only send crosses the scope gate (access-01, access-22).
		if owner.ID == admin.ID {
			refusedMessage(t, in, a, owner.InboxID, "GET", "")
		} else {
			refusedMessage(t, in, a, owner.InboxID, "GET", "read")
		}
		h := history(t, in, owner, owner.InboxID, "")
		if len(h.Items) != 1 || h.Items[0].Seq != r.Seq || h.Items[0].Sender != a.ID {
			t.Fatalf("owner history %+v", h)
		}
	}
	refusedMessage(t, in, a, other.InboxID, "POST", "")
}

func TestRule_channel_07_InboxThroughAPI(t *testing.T) {
	in := apitest.StartReal(t)
	owner, a := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	r := send(t, in, a, owner.InboxID, map[string]any{"content": "private"})
	refusedMessage(t, in, a, owner.InboxID, "GET", "read")
	h := history(t, in, owner, owner.InboxID, "")
	if len(h.Items) != 1 || h.Items[0].Seq != r.Seq {
		t.Fatalf("history %+v", h)
	}
}

func TestRule_channel_02_ChatHoldsMessages(t *testing.T) {
	in, a, ch := messageSetup(t)
	r := send(t, in, a, ch, map[string]any{"subject": "heading", "content": "first", "metadata": map[string]string{"key": "value", "empty": ""}})
	reply := send(t, in, a, ch, map[string]any{"content": "second", "reply_to": r.Seq})
	if reply.ThreadRoot == nil || *reply.ThreadRoot != r.Seq {
		t.Fatalf("reply %+v", reply)
	}
	h := history(t, in, a, ch, "?limit=1")
	if len(h.Items) != 1 || h.Items[0].Seq != reply.Seq || h.Items[0].ReplyTo == nil || *h.Items[0].ReplyTo != r.Seq || h.HasOlder == nil || !*h.HasOlder || h.HasNewer != nil || h.LowestRetainedSeq == nil || *h.LowestRetainedSeq != r.Seq {
		t.Fatalf("history %+v", h)
	}
	h = history(t, in, a, ch, fmt.Sprintf("?before=%d", reply.Seq))
	if len(h.Items) != 1 || h.Items[0].Seq != r.Seq || h.Items[0].Subject == nil || *h.Items[0].Subject != "heading" || h.Items[0].Metadata == nil || len(*h.Items[0].Metadata) != 1 || (*h.Items[0].Metadata)["key"] != "value" {
		t.Fatalf("history %+v", h)
	}
	status, raw := in.Do(t, "GET", messagesURL(ch)+"?before=2&after=1", &a, nil)
	wantProblem(t, in, status, raw, 400, "validation")
}

func TestRule_channel_14_HiddenChannelMessages(t *testing.T) {
	in, a, ch := messageSetup(t)
	r := send(t, in, a, ch, map[string]any{"content": "first"})
	db, ctx := in.Env.DB, t.Context()
	s := channels.NewStore(db)
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := s.LockLive(ctx, tx, ch); err != nil {
			return err
		}
		return s.Hide(ctx, tx, ch)
	}); err != nil {
		t.Fatal(err)
	}
	refusedMessage(t, in, a, ch, "GET", "")
	status, raw := in.Do(t, "POST", messagesURL(ch), &a, map[string]any{"content": "reply", "reply_to": r.Seq})
	wantProblem(t, in, status, raw, 404, "not_found")
}

func TestRule_glossary_09_MessageTimes(t *testing.T) {
	in, a, ch := messageSetup(t)
	var prev api.SendResult
	for range 50 {
		r := send(t, in, a, ch, map[string]any{"content": "clock"})
		if r.Seq <= prev.Seq || time.Time(r.CreatedAt).Before(time.Time(prev.CreatedAt)) || time.Time(r.CreatedAt).Nanosecond()%1_000_000 != 0 {
			t.Fatalf("prev %+v next %+v", prev, r)
		}
		prev = r
	}
}

func TestRule_api_30_SendCharged(t *testing.T) {
	in, a, ch := messageSetup(t, func(c *config.Config) {
		c.MaxRequestBytes = 8192
		c.RateWriteBytesPerMinute = 8192
	})
	body := map[string]any{"content": strings.Repeat("x", 7000)}
	send(t, in, a, ch, body)
	status, raw := in.Do(t, "POST", messagesURL(ch), &a, body)
	wantProblem(t, in, status, raw, 429, "rate_limited")
	if len(history(t, in, a, ch, "").Items) != 1 {
		t.Fatal("rate-limited send wrote a message")
	}
}

func TestSend_AfterSenderRetired(t *testing.T) {
	sendDuringChange(t, 401, "unauthenticated", func(in *apitest.Instance, a fixture.Agent, _ int64) error {
		db := in.Env.DB
		d := db.Dialect()
		_, err := db.SQL().ExecContext(t.Context(), "UPDATE identities SET retired_at="+d.Now()+" WHERE id="+d.Placeholder(1), a.ID)
		return err
	})
}

func TestSend_AfterWriteRevoked(t *testing.T) {
	sendDuringChange(t, 403, "forbidden", func(in *apitest.Instance, a fixture.Agent, ch int64) error {
		return channels.SetACLForTest(t.Context(), in.Env.DB, ch, []access.Entry{messageGrant(t, a, "read")})
	})
}

func TestSend_AfterChannelHidden(t *testing.T) {
	sendDuringChange(t, 404, "not_found", func(in *apitest.Instance, _ fixture.Agent, ch int64) error {
		ctx, db := t.Context(), in.Env.DB
		s := channels.NewStore(db)
		return db.InTx(ctx, func(tx *sql.Tx) error {
			if _, err := s.LockLive(ctx, tx, ch); err != nil {
				return err
			}
			return s.Hide(ctx, tx, ch)
		})
	})
}

func sendDuringChange(t *testing.T, want int, code string, change func(*apitest.Instance, fixture.Agent, int64) error) {
	t.Helper()
	in, a, ch := messageSetup(t)
	db, ctx := in.Env.DB, t.Context()
	d := db.Dialect()
	before, _, err := counters.Read(ctx, db.SQL(), d)
	if err != nil {
		t.Fatal(err)
	}
	reached, release := hook.Pause(t, "chat.send.before_lock")
	defer release()
	var status int
	var raw []byte
	done := make(chan error, 1)
	go func() {
		var err error
		status, raw, err = in.TryDo(ctx, "POST", messagesURL(ch), &a, map[string]any{"content": "late"})
		done <- err
	}()
	select {
	case <-reached:
	case e := <-done:
		t.Fatalf("early send %d %s %v", status, raw, e)
	case <-time.After(30 * time.Second):
		t.Fatal("send did not reach lock")
	}
	if err := change(in, a, ch); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	wantProblem(t, in, status, raw, want, code)
	after, _, err := counters.Read(ctx, db.SQL(), d)
	if err != nil || before != after {
		t.Fatalf("counter %d to %d: %v", before, after, err)
	}
	var n int
	if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM messages WHERE channel_id="+d.Placeholder(1), ch).Scan(&n); err != nil || n != 0 {
		t.Fatalf("messages %d: %v", n, err)
	}
}

func TestSend_CounterLockTimeout(t *testing.T) {
	in, a, ch := messageSetup(t)
	db, ctx := in.Env.DB, t.Context()
	tx, err := db.SQL().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, _, err := counters.NextSeq(ctx, tx, db.Dialect(), store.LockWait); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"content": "blocked"}
	status, raw := in.Do(t, "POST", messagesURL(ch), &a, body)
	wantProblem(t, in, status, raw, 503, "unavailable")
	if _, retry, _ := in.Problem(t, raw); !retry {
		t.Fatalf("non-retryable %s", raw)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	send(t, in, a, ch, body)
	if len(history(t, in, a, ch, "").Items) != 1 {
		t.Fatal("unexpected message count")
	}
}

func TestSend_ReplyTargetAndReplay(t *testing.T) {
	in, a, ch := messageSetup(t)
	other := fixture.NewChannel(t, in.Env, a)
	first := send(t, in, a, ch, map[string]any{"content": "root"})
	body := map[string]any{"content": "reply", "reply_to": first.Seq}
	status, raw := in.Do(t, "POST", messagesURL(other), &a, body)
	wantProblem(t, in, status, raw, 400, "validation")
	_, _, errs := in.Problem(t, raw)
	if len(errs) != 1 || errs[0]["member"] != "reply_to" || errs[0]["reason"] != "reply_target_invalid" {
		t.Fatalf("refusal %s", raw)
	}
	const key = "b9973ae0-681c-4666-9657-37a6742ccba7"
	r := send(t, in, a, ch, body, "Idempotency-Key", key)
	if r.ThreadRoot == nil || *r.ThreadRoot != first.Seq {
		t.Fatalf("reply %+v", r)
	}
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, ch, []access.Entry{messageGrant(t, a, "write")}); err != nil {
		t.Fatal(err)
	}
	replayed := send(t, in, a, ch, body, "Idempotency-Key", key)
	if replayed.ThreadRoot != nil || replayed.Seq != r.Seq || !time.Time(replayed.CreatedAt).Equal(time.Time(r.CreatedAt)) {
		t.Fatalf("replay %+v", replayed)
	}
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, ch, nil); err != nil {
		t.Fatal(err)
	}
	status, raw = in.Do(t, "POST", messagesURL(ch), &a, body, "Idempotency-Key", key)
	wantProblem(t, in, status, raw, 404, "not_found")
}

// TestSend_Measure reports end-to-end HTTP throughput on a shared channel.
// Run explicitly with AGENTMESH_TEST_MEASURE_SECONDS as the total deadline.
// Exclude fixture setup, use a separate identity per writer and never retry.
func TestSend_Measure(t *testing.T) {
	v := os.Getenv("AGENTMESH_TEST_MEASURE_SECONDS")
	if v == "" {
		t.Skip("AGENTMESH_TEST_MEASURE_SECONDS is not set")
	}
	seconds, err := strconv.Atoi(v)
	if err != nil || seconds < 1 || seconds > 3600 {
		t.Fatal("measurement deadline must be 1 to 3600 seconds")
	}
	in := apitest.StartReal(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Duration(seconds)*time.Second)
	defer cancel()
	var agents [4]fixture.Agent
	for i := range agents {
		agents[i] = fixture.NewAgent(t, in.Env)
	}
	// Measure a maximum-size body separately from the contention runs.
	ch := fixture.NewChannel(t, in.Env, agents[0])
	startLarge := time.Now()
	status, raw, err := in.TryDo(ctx, "POST", messagesURL(ch), &agents[0], map[string]any{"content": strings.Repeat("x", 65536)})
	if err == nil && status == 503 {
		_, retry, _ := in.Problem(t, raw)
		t.Errorf("64 KiB: HTTP 503, retryable=%v", retry)
	} else if err != nil || status != 201 {
		t.Fatalf("64 KiB: status %d, %v", status, err)
	}
	t.Logf("%s: 64 KiB send took %v, status %d", in.Env.Engine, time.Since(startLarge), status)
	const total = 20
	for _, writers := range []int{1, 4} {
		ch := fixture.NewChannel(t, in.Env, agents[0])
		target := messagesURL(ch)
		var wg sync.WaitGroup
		var successes, unavailable, nonretryable [4]int
		start := time.Now()
		for i := range writers {
			wg.Go(func() {
				for n := range total / writers {
					before := time.Now()
					status, raw, err := in.TryDo(ctx, "POST", target, &agents[i], map[string]any{"content": "measurement"})
					t.Logf("writer %d request %d: %v, status %d", i, n, time.Since(before), status)
					if err == nil && status == 503 {
						var prob struct{ Retryable *bool }
						if err := json.Unmarshal(raw, &prob); err != nil || prob.Retryable == nil {
							t.Errorf("writer %d: malformed HTTP 503", i)
							return
						}
						if *prob.Retryable {
							unavailable[i]++
						} else {
							nonretryable[i]++
						}
						continue
					}
					if err != nil || status != 201 {
						t.Errorf("writer %d: status %d, %v", i, status, err)
						return
					}
					successes[i]++
				}
			})
		}
		wg.Wait()
		elapsed := time.Since(start)
		var sent, busy, failed int
		for i := range writers {
			sent += successes[i]
			busy += unavailable[i]
			failed += nonretryable[i]
		}
		t.Logf("%s: %d writers, %d sends, %d retryable and %d non-retryable HTTP 503s in %v, %.2f sends/s", in.Env.Engine, writers, sent, busy, failed, elapsed, float64(sent)/elapsed.Seconds())
		if failed != 0 || sent == 0 || sent+busy != total {
			t.Errorf("invalid throughput sample for %d writers", writers)
		}
	}
}

// A writer without read may reply to its own messages. Every other target
// must be indistinguishable from a missing sequence (message-30).
func TestSend_WriteOnlyReply(t *testing.T) {
	in := apitest.StartReal(t)
	owner, writer := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	ch := fixture.NewChannel(t, in.Env, owner, messageGrant(t, owner, "read", "write"), messageGrant(t, writer, "write"))
	foreign := send(t, in, owner, ch, map[string]any{"content": "private"})
	own := send(t, in, writer, ch, map[string]any{"content": "mine"})
	refusal := func(seq int64) map[string]any {
		t.Helper()
		status, raw := in.Do(t, "POST", messagesURL(ch), &writer, map[string]any{"content": "reply", "reply_to": seq})
		wantProblem(t, in, status, raw, 400, "validation")
		_, _, errs := in.Problem(t, raw)
		if len(errs) != 1 || errs[0]["member"] != "reply_to" || errs[0]["reason"] != "reply_target_invalid" {
			t.Fatalf("refusal %s", raw)
		}
		return comparableProblem(t, raw)
	}
	if denied, missing := refusal(foreign.Seq), refusal(own.Seq+1); !reflect.DeepEqual(denied, missing) {
		t.Fatalf("reply revealed target: denied %+v missing %+v", denied, missing)
	}
	r := send(t, in, writer, ch, map[string]any{"content": "reply", "reply_to": own.Seq})
	if r.ThreadRoot != nil {
		t.Fatal("write-only reply revealed the thread root")
	}
	h := history(t, in, owner, ch, "")
	if len(h.Items) != 3 || h.Items[0].Seq != r.Seq || h.Items[0].ThreadRoot != own.Seq {
		t.Fatalf("stored reply %+v", h)
	}
}

// An admin whose only read grant comes from the admins group loses it
// before LockCaller. The explicit write grant still permits the send.
func TestSend_AfterSenderDemoted(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	read, err := channels.CreationEntry(0, "admins", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	ch := fixture.NewChannel(t, in.Env, a, read, messageGrant(t, a, "write"))
	first := send(t, in, a, ch, map[string]any{"content": "first"})
	if first.ThreadRoot == nil {
		t.Fatal("missing root before demotion")
	}
	ctx, db := t.Context(), in.Env.DB
	reached, release := hook.Pause(t, "chat.send.before_lock")
	defer release()
	var status int
	var raw []byte
	done := make(chan error, 1)
	go func() {
		var e error
		status, raw, e = in.TryDo(ctx, "POST", messagesURL(ch), &a, map[string]any{"content": "second", "reply_to": first.Seq})
		done <- e
	}()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("early send %d %s %v", status, raw, err)
	case <-time.After(30 * time.Second):
		t.Fatal("send did not reach lock")
	}
	d := db.Dialect()
	if _, err := db.SQL().ExecContext(ctx, "UPDATE identities SET admin="+d.Placeholder(1)+" WHERE id="+d.Placeholder(2), d.Bool(false), a.ID); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var r api.SendResult
	if err := json.Unmarshal(raw, &r); err != nil || status != 201 || r.Seq <= first.Seq || r.ThreadRoot != nil {
		t.Fatalf("demoted sender %d %s", status, raw)
	}
}

// TestRule_message_50_HistoryByteBoundAndContinuation exercises the 1 MiB page
// bound (#144), filtered 1,000-row scan budget (#148), next_before/next_after
// continuation fields, and unchanged access/validation refusals over HTTP.
func TestRule_message_50_HistoryByteBoundAndContinuation(t *testing.T) {
	in, a, ch := messageSetup(t)
	body64k := strings.Repeat("a", store.MaxTextBytes)
	var sent []int64
	for range 20 {
		sent = append(sent, send(t, in, a, ch, map[string]any{"content": body64k}).Seq)
	}

	// Descending 1 MiB split: 16 items with next_before, then 4 with nil next_before.
	p1 := history(t, in, a, ch, "?limit=200")
	if len(p1.Items) != 16 || p1.HasOlder == nil || !*p1.HasOlder || p1.NextBefore == nil || *p1.NextBefore != p1.Items[15].Seq || p1.NextAfter != nil {
		t.Fatalf("desc page 1: len=%d has_older=%v next_before=%v next_after=%v", len(p1.Items), p1.HasOlder, p1.NextBefore, p1.NextAfter)
	}
	p2 := history(t, in, a, ch, fmt.Sprintf("?limit=200&before=%d", *p1.NextBefore))
	if len(p2.Items) != 4 || p2.HasOlder == nil || *p2.HasOlder || p2.NextBefore != nil {
		t.Fatalf("desc page 2: len=%d has_older=%v next_before=%v", len(p2.Items), p2.HasOlder, p2.NextBefore)
	}

	// Ascending 1 MiB split from after=sent[0]: 16 items with next_after, then 3 with nil next_after.
	a1 := history(t, in, a, ch, fmt.Sprintf("?limit=200&after=%d", sent[0]))
	if len(a1.Items) != 16 || a1.HasNewer == nil || !*a1.HasNewer || a1.NextAfter == nil || *a1.NextAfter != a1.Items[15].Seq || a1.NextBefore != nil {
		t.Fatalf("asc page 1: len=%d has_newer=%v next_after=%v", len(a1.Items), a1.HasNewer, a1.NextAfter)
	}
	a2 := history(t, in, a, ch, fmt.Sprintf("?limit=200&after=%d", *a1.NextAfter))
	if len(a2.Items) != 3 || a2.HasNewer == nil || *a2.HasNewer || a2.NextAfter != nil {
		t.Fatalf("asc page 2: len=%d has_newer=%v next_after=%v", len(a2.Items), a2.HasNewer, a2.NextAfter)
	}

	// Budget-exhausted empty filtered page carries has_older=true and next_before;
	// following next_before finds the match at exact position 1001.
	target := fixture.NewAgent(t, in.Env)
	chBudget := fixture.NewChannel(t, in.Env, a, messageGrant(t, a, "read", "write"), messageGrant(t, target, "read", "write"))
	match := send(t, in, target, chBudget, map[string]any{"content": "found-at-1001"})
	seed := send(t, in, a, chBudget, map[string]any{"content": "noise"})
	ctx, db := t.Context(), in.Env.DB
	d := db.Dialect()
	p := d.Placeholder
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := idrow.LockLive(ctx, tx, d, a.ID); err != nil {
			return err
		}
		if _, err := channels.NewStore(db).LockLive(ctx, tx, chBudget); err != nil {
			return err
		}
		next, _, err := counters.NextSeq(ctx, tx, d, store.LockWait)
		if err != nil {
			return err
		}
		const extra = messages.MaxScan - 1
		//nolint:gosec // Fixed SQL shape; only dialect placeholders are interpolated.
		if _, err := tx.ExecContext(ctx, "UPDATE counters SET value=value+"+p(1)+" WHERE name="+p(2), extra-1, counters.CommitOrder); err != nil {
			return err
		}
		gen := "(SELECT LEVEL-1 AS n FROM dual CONNECT BY LEVEL <= " + p(3) + ") g"
		if d.Engine() == dialect.Postgres {
			gen = "generate_series(0, " + p(3) + "::bigint - 1) AS g(n)"
		}
		//nolint:gosec // Fixed SQL shape; all parameters are bound.
		stmt := "INSERT INTO messages (seq,channel_id,sender_id,sender_kind,created_at,msg_type,content,thread_root,redacted,size_bytes)" +
			" SELECT " + p(1) + "+g.n,m.channel_id,m.sender_id,m.sender_kind,m.created_at,m.msg_type,m.content," + p(2) + "+g.n,m.redacted,m.size_bytes" +
			" FROM messages m CROSS JOIN " + gen + " WHERE m.seq=" + p(4)
		_, err = tx.ExecContext(ctx, stmt, next, next, extra, seed.Seq)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f1 := history(t, in, a, chBudget, fmt.Sprintf("?limit=50&sender=%d", target.ID))
	if len(f1.Items) != 0 || f1.HasOlder == nil || !*f1.HasOlder || f1.NextBefore == nil || *f1.NextBefore != seed.Seq {
		t.Fatalf("filtered empty page 1: len=%d has_older=%v next_before=%v want %d", len(f1.Items), f1.HasOlder, f1.NextBefore, seed.Seq)
	}
	f2 := history(t, in, a, chBudget, fmt.Sprintf("?limit=50&sender=%d&before=%d", target.ID, *f1.NextBefore))
	if len(f2.Items) != 1 || f2.Items[0].Seq != match.Seq || f2.HasOlder == nil || *f2.HasOlder || f2.NextBefore != nil {
		t.Fatalf("filtered page 2: len=%d has_older=%v next_before=%v", len(f2.Items), f2.HasOlder, f2.NextBefore)
	}

	// Unreadable, hidden, and other-scope channels answer as before; invalid queries refused.
	outsider := fixture.NewAgent(t, in.Env)
	chPrivate := fixture.NewChannel(t, in.Env, a, messageGrant(t, a, "read", "write"))
	status, raw := in.Do(t, "GET", messagesURL(chPrivate)+fmt.Sprintf("?sender=%d", target.ID), &outsider, nil)
	wantProblem(t, in, status, raw, 404, "not_found")
	chWriteOnly := fixture.NewChannel(t, in.Env, a, messageGrant(t, a, "read", "write"), messageGrant(t, outsider, "write"))
	status, raw = in.Do(t, "GET", messagesURL(chWriteOnly)+fmt.Sprintf("?sender=%d", target.ID), &outsider, nil)
	wantProblem(t, in, status, raw, 403, "forbidden")
	otherScope := fixture.NewScope(t, in.Env, in.Env.Unique("histscope"))
	scoped := fixture.NewAgent(t, in.Env, fixture.WithScope(otherScope))
	status, raw = in.Do(t, "GET", messagesURL(chBudget)+fmt.Sprintf("?sender=%d", target.ID), &scoped, nil)
	wantProblem(t, in, status, raw, 404, "not_found")

	for _, badQuery := range []string{"?before=10&after=5", "?limit=0", "?limit=201", "?before=-1", "?after=-1"} {
		status, raw = in.Do(t, "GET", messagesURL(ch)+badQuery, &a, nil)
		wantProblem(t, in, status, raw, 400, "validation")
	}
}
