//go:build apitest

package cross

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/idempotency"
	"github.com/ericfitz/agentmesh/internal/store/identities"
)

const idemHeader = "Idempotency-Key"

func messagesPath(ch int64) string     { return fmt.Sprintf("/v1/channels/%d/messages", ch) }
func subscriptionPath(ch int64) string { return fmt.Sprintf("/v1/channels/%d/subscription", ch) }
func revokePath(id int64) string       { return fmt.Sprintf("/v1/enrollment-tokens/%d/revoke", id) }
func retirePath(id int64) string       { return fmt.Sprintf("/v1/identities/%d/retire", id) }

func setReplayPermission(t *testing.T, in *apitest.Instance, ch, identity int64, permissions ...string) {
	t.Helper()
	entry, err := channels.CreationEntry(identity, "", permissions)
	if err != nil {
		t.Fatal(err)
	}
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, ch, []access.Entry{entry}); err != nil {
		t.Fatal(err)
	}
}

func checkCount(t *testing.T, in *apitest.Instance, want int, query string, args ...any) {
	t.Helper()
	var n int
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatal(in.Env.DB.Describe("check replay state", err))
	}
	if n != want {
		t.Fatalf("row count = %d, want %d", n, want)
	}
}

// Check the problem envelope too. A denial must never carry the stored
// success fields (such as seq, created_at or the target identity).
func requireProblem(t *testing.T, status int, raw []byte, want int, code string, retry bool) map[string]any {
	t.Helper()
	var fields map[string]any
	if status != want || json.Unmarshal(raw, &fields) != nil || fields["code"] != code ||
		fields["status"] != float64(want) || fields["retryable"] != retry {
		t.Fatalf("HTTP %d, want %d %s retryable=%t", status, want, code, retry)
	}
	for key := range fields {
		switch key {
		case "type", "title", "status", "code", "detail", "retryable", "request_id", "errors":
		default:
			t.Fatal("unexpected problem field")
		}
	}
	return fields
}

// api-50 excludes secret-issuing operations. Revocation returns only the
// token's public record. Count commits even for naturally idempotent writes.
func repeatWrite(t *testing.T, in *apitest.Instance, a fixture.Agent, method, path string, body any, want int) {
	t.Helper()
	key := in.Env.Unique("repeat")
	commits := hook.Count(t, "idempotency.before_commit")
	status, first := in.Do(t, method, path, &a, body, idemHeader, key)
	if status != want {
		t.Fatalf("first HTTP %d, want %d", status, want)
	}
	status, replay := in.Do(t, method, path, &a, body, idemHeader, key)
	if status != want || !bytes.Equal(first, replay) || commits() != 1 {
		t.Fatalf("replay HTTP %d, equal bodies=%t, commits=%d, want %d, true, 1", status, bytes.Equal(first, replay), commits(), want)
	}
}

func oneAudit(t *testing.T, in *apitest.Instance, actor fixture.Agent, operation string) {
	t.Helper()
	var n int
	for _, rec := range logRecords(t, in.LogText()) {
		if rec["audit"] == true && rec["operation"] == operation && rec["actor"] == actor.Name {
			if rec["outcome"] != "ok" {
				t.Fatal("unexpected audit outcome")
			}
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%s audit lines = %d, want 1", operation, n)
	}
}

func TestRule_api_50_AcceptedOnEight(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	p := in.Env.DB.Dialect().Placeholder
	t.Run("createChannel", func(t *testing.T) {
		name := in.Env.Unique("once")
		repeatWrite(t, in, a, "POST", "/v1/channels", map[string]string{"name": name, "kind": "chat"}, 201)
		checkCount(t, in, 1, "SELECT COUNT(*) FROM channels WHERE name="+p(1), name)
	})
	t.Run("sendMessage", func(t *testing.T) {
		ch := fixture.NewChannel(t, in.Env, a)
		repeatWrite(t, in, a, "POST", messagesPath(ch), map[string]string{"content": "once"}, 201)
		checkCount(t, in, 1, "SELECT COUNT(*) FROM messages WHERE channel_id="+p(1), ch)
	})
	t.Run("subscribe", func(t *testing.T) {
		ch := fixture.NewChannel(t, in.Env, a)
		repeatWrite(t, in, a, "PUT", subscriptionPath(ch), nil, 200)
		checkCount(t, in, 1, "SELECT COUNT(*) FROM subscriptions WHERE identity_id="+p(1)+" AND channel_id="+p(2), a.ID, ch)
	})
	t.Run("unsubscribe", func(t *testing.T) {
		ch := fixture.NewChannel(t, in.Env, a)
		path := subscriptionPath(ch)
		if st, _ := in.Do(t, "PUT", path, &a, nil); st != 200 {
			t.Fatalf("subscribe HTTP %d", st)
		}
		repeatWrite(t, in, a, "DELETE", path, nil, 204)
		checkCount(t, in, 0, "SELECT COUNT(*) FROM subscriptions WHERE identity_id="+p(1)+" AND channel_id="+p(2), a.ID, ch)
	})
	t.Run("closeSession", func(t *testing.T) {
		id := fixture.OpenSession(t, in.Env, a)
		repeatWrite(t, in, a, "DELETE", "/v1/sessions/"+id, nil, 204)
		checkCount(t, in, 1, "SELECT COUNT(*) FROM sessions WHERE identity_id="+p(1)+" AND closed_at IS NOT NULL AND watch_generation=1", a.ID)
	})
	t.Run("revokeEnrollmentToken", func(t *testing.T) {
		admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
		id := createToken(t, in, admin)
		repeatWrite(t, in, admin, "POST", revokePath(id), nil, 200)
		checkCount(t, in, 1, "SELECT COUNT(*) FROM enroll_tokens WHERE id="+p(1)+" AND revoked_at IS NOT NULL", id)
		oneAudit(t, in, admin, "revoke_enrollment_token")
	})
	t.Run("createScope", func(t *testing.T) {
		admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
		name := in.Env.Unique("once")
		repeatWrite(t, in, admin, "POST", "/v1/scopes", map[string]string{"name": name}, 201)
		checkCount(t, in, 1, "SELECT COUNT(*) FROM scopes WHERE name="+p(1), name)
		oneAudit(t, in, admin, "create_scope")
	})
	t.Run("retireIdentity", func(t *testing.T) {
		admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
		target := fixture.NewAgent(t, in.Env)
		repeatWrite(t, in, admin, "POST", retirePath(target.ID), nil, 200)
		checkCount(t, in, 1, "SELECT COUNT(*) FROM identities WHERE id="+p(1)+" AND retired_at IS NOT NULL", target.ID)
		oneAudit(t, in, admin, "retire_identity")
	})
}

func TestRule_api_51_FingerprintParts(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	path := messagesPath(fixture.NewChannel(t, in.Env, a))
	other := messagesPath(fixture.NewChannel(t, in.Env, a))
	first, second := fixture.OpenSession(t, in.Env, a), fixture.OpenSession(t, in.Env, a)
	key := in.Env.Unique("fingerprint")
	send := func(t *testing.T, path, content, session string) (int, []byte) {
		t.Helper()
		return in.Do(t, "POST", path, &a, map[string]string{"content": content}, idemHeader, key, "Agentmesh-Session", session)
	}
	if st, _ := send(t, path, "one", first); st != 201 {
		t.Fatalf("initial send HTTP %d", st)
	}
	for _, tc := range []struct{ name, path, content, session string }{
		{"body", path, "two", first},
		// sendMessage declares no query parameters. TestIdempotency_Fingerprint covers RawQuery.
		{"path", other, "one", first},
		{"session", path, "one", second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, raw := send(t, tc.path, tc.content, tc.session)
			requireProblem(t, st, raw, 409, "conflict", false)
		})
	}
}

func TestRule_api_51_ReplayForCurrentAccess_CreateChannel(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	name, key := in.Env.Unique("visible"), in.Env.Unique("create")
	create := func() []byte {
		t.Helper()
		st, raw := in.Do(t, "POST", "/v1/channels", &a, map[string]string{"name": name, "kind": "chat"}, idemHeader, key)
		if st != 201 {
			t.Fatalf("create HTTP %d", st)
		}
		return raw
	}
	var first api.Channel
	if json.Unmarshal(create(), &first) != nil || first.Id <= 0 || first.Name != name {
		t.Fatal("expected the full channel")
	}
	db := in.Env.DB
	if err := channels.SetACLForTest(t.Context(), db, first.Id, nil); err != nil {
		t.Fatal(err)
	}
	receipt := create()
	var ids map[string]int64
	if json.Unmarshal(receipt, &ids) != nil || len(ids) != 1 || ids["id"] != first.Id {
		t.Fatal("expected only the original channel id")
	}
	ctx := t.Context()
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		s := channels.NewStore(db)
		if _, err := s.LockLive(ctx, tx, first.Id); err != nil {
			return err
		}
		return s.Hide(ctx, tx, first.Id)
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(create(), receipt) {
		t.Fatal("ACL-removed and hidden channel receipts differ")
	}
}

func sentResult(t *testing.T, st int, raw []byte) api.SendResult {
	t.Helper()
	var result api.SendResult
	if st != 201 || json.Unmarshal(raw, &result) != nil || result.Seq <= 0 || time.Time(result.CreatedAt).IsZero() {
		t.Fatalf("expected 201 with seq and created_at, got HTTP %d", st)
	}
	return result
}

func TestRule_api_51_ReplayForCurrentAccess_Send(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	ch := fixture.NewChannel(t, in.Env, a)
	path := messagesPath(ch)
	st, raw := in.Do(t, "POST", path, &a, map[string]string{"content": "root"})
	root := sentResult(t, st, raw)
	key := in.Env.Unique("reply")
	send := func() api.SendResult {
		t.Helper()
		st, raw := in.Do(t, "POST", path, &a, map[string]any{"content": "reply", "reply_to": root.Seq}, idemHeader, key)
		r := sentResult(t, st, raw)
		if r.ThreadRoot == nil && bytes.Contains(raw, []byte(`"thread_root"`)) {
			t.Fatal("unreadable thread_root must be omitted")
		}
		return r
	}
	first := send()
	if first.ThreadRoot == nil || *first.ThreadRoot != root.Seq || first.Seq == root.Seq {
		t.Fatal("missing thread root on reply")
	}
	check := func(read bool) {
		t.Helper()
		r := send()
		if r.Seq != first.Seq || !time.Time(r.CreatedAt).Equal(time.Time(first.CreatedAt)) || (r.ThreadRoot != nil) != read || (r.ThreadRoot != nil && *r.ThreadRoot != root.Seq) {
			t.Fatalf("replayed receipt changed or thread_root visibility wrong (read=%t)", read)
		}
	}
	check(true)
	// api-51 and message-30 permit a write-only sender to replay the
	// receipt, but withhold the root even if the sender once saw it.
	db := in.Env.DB
	setReplayPermission(t, in, ch, a.ID, "write")
	check(false)
	//nolint:gosec // Only the dialect placeholder is interpolated. The sequence is bound.
	res, err := db.SQL().ExecContext(t.Context(), "DELETE FROM messages WHERE seq="+db.Dialect().Placeholder(1), first.Seq)
	if err != nil {
		t.Fatal(db.Describe("remove reply", err))
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatal("expected to remove one reply")
	}
	check(false)
	setReplayPermission(t, in, ch, a.ID, "read", "write")
	check(true)
	checkCount(t, in, 1, "SELECT COUNT(*) FROM messages WHERE channel_id="+db.Dialect().Placeholder(1), ch)
}

func TestRule_api_51_KeyScopedToIdentity(t *testing.T) {
	in := apitest.StartReal(t)
	a, b := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	ch := fixture.NewChannel(t, in.Env, a)
	key := in.Env.Unique("shared")
	send := func(who fixture.Agent) int64 {
		t.Helper()
		st, raw := in.Do(t, "POST", messagesPath(ch), &who, map[string]string{"content": "same"}, idemHeader, key)
		return sentResult(t, st, raw).Seq
	}
	first, second := send(a), send(b)
	if first == second || send(a) != first || send(b) != second {
		t.Fatal("api-51 replay crossed identity boundaries")
	}
	p := in.Env.DB.Dialect().Placeholder
	checkCount(t, in, 1, "SELECT COUNT(*) FROM messages WHERE seq="+p(1)+" AND sender_id="+p(2), second, b.ID)
}

func TestRule_api_51_ReplayAfterAuthorizationLost(t *testing.T) {
	in := apitest.StartReal(t)
	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{
		{"read_only", 403, "forbidden"},
		{"lapsed", 409, "session_lapsed"},
		{"closed", 404, "not_found"},
		{"retired", 401, "unauthenticated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := fixture.NewAgent(t, in.Env)
			ch := fixture.NewChannel(t, in.Env, a)
			key := in.Env.Unique("denied")
			hdr := []string{idemHeader, key}
			var session string
			if tc.name == "lapsed" || tc.name == "closed" {
				session = fixture.OpenSession(t, in.Env, a)
				hdr = append(hdr, "Agentmesh-Session", session)
			}
			send := func() (int, []byte) {
				return in.Do(t, "POST", messagesPath(ch), &a, map[string]string{"content": "before"}, hdr...)
			}
			st, raw := send()
			sentResult(t, st, raw)
			// api-51 rechecks the caller, session and write permission.
			switch tc.name {
			case "read_only":
				setReplayPermission(t, in, ch, a.ID, "read")
			case "lapsed":
				id, err := strconv.ParseInt(session, 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				fixture.MoveSessionLease(t, in.Env, id, -time.Minute)
			case "closed":
				if st, _ := in.Do(t, "DELETE", "/v1/sessions/"+session, &a, nil); st != 204 {
					t.Fatalf("close HTTP %d", st)
				}
			case "retired":
				admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
				if st, _ := in.Do(t, "POST", retirePath(a.ID), &admin, nil); st != 200 {
					t.Fatalf("retire HTTP %d", st)
				}
			}
			st, raw = send()
			requireProblem(t, st, raw, tc.status, tc.code, false)
			checkCount(t, in, 1, "SELECT COUNT(*) FROM messages WHERE channel_id="+in.Env.DB.Dialect().Placeholder(1), ch)
		})
	}
}

func TestRule_api_51_ConcurrentSameKeyAPI(t *testing.T) {
	left, right := apitest.StartRealPair(t)
	a := fixture.NewAgent(t, left.Env)
	ch := fixture.NewChannel(t, left.Env, a)
	key := left.Env.Unique("concurrent")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	reached, release := hook.Pause(t, "idempotency.before_mutation")
	defer release()
	body := map[string]string{"content": "together"}
	done := make(chan raceOutcome, 1)
	go func() {
		st, raw, err := left.TryDo(ctx, "POST", messagesPath(ch), &a, body, idemHeader, key)
		done <- raceOutcome{st, raw, err}
	}()
	select {
	case <-reached:
	case <-done:
		t.Fatal("send ended before receipt lock")
	case <-ctx.Done():
		t.Fatal("send did not lock receipt")
	}
	st, raw, err := right.TryDo(ctx, "POST", messagesPath(ch), &a, body, idemHeader, key)
	if err != nil {
		t.Fatal("concurrent send failed")
	}
	requireProblem(t, st, raw, 409, "conflict", true)
	release()
	winner := <-done
	if winner.err != nil {
		t.Fatal("initial send failed")
	}
	sentResult(t, winner.status, winner.raw)
	st, raw = right.Do(t, "POST", messagesPath(ch), &a, body, idemHeader, key)
	if st != 201 || !bytes.Equal(raw, winner.raw) {
		t.Fatal("retry did not replay the first success")
	}
	checkCount(t, left, 1, "SELECT COUNT(*) FROM messages WHERE channel_id="+left.Env.DB.Dialect().Placeholder(1), ch)
}

func storedConflict(t *testing.T, in *apitest.Instance, a fixture.Agent, method, path string, body any) {
	t.Helper()
	// api-52 stores the code and member errors. Fix the request ID so
	// that the generic replay detail is the only expected difference.
	const rid = "bcb49db1-a403-444e-a158-28d5b258e19a"
	key := in.Env.Unique("conflict")
	call := func() map[string]any {
		t.Helper()
		st, raw := in.Do(t, method, path, &a, body, idemHeader, key, "X-Request-Id", rid)
		return requireProblem(t, st, raw, 409, "conflict", false)
	}
	first := call()
	p := in.Env.DB.Dialect().Placeholder
	check := func() {
		t.Helper()
		checkCount(t, in, 1, "SELECT COUNT(*) FROM idem_receipts WHERE identity_id="+p(1)+" AND idem_key="+p(2)+" AND completed_at IS NOT NULL AND problem_code='conflict'", a.ID, key)
	}
	check()
	replay := call()
	if first["request_id"] != rid || replay["detail"] != idempotency.ReplayDetail {
		t.Fatal("missing fixed request id or replay detail")
	}
	delete(first, "detail")
	delete(replay, "detail")
	if !reflect.DeepEqual(first, replay) {
		t.Fatal("stored conflict changed on replay")
	}
	check()
}

func TestRule_api_52_StoredErrorReplayed(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	storedConflict(t, in, a, "DELETE", subscriptionPath(a.InboxID), nil)
	p := in.Env.DB.Dialect().Placeholder
	checkCount(t, in, 1, "SELECT COUNT(*) FROM subscriptions WHERE identity_id="+p(1)+" AND channel_id="+p(2), a.ID, a.InboxID)
}

func TestRule_api_52_NameConflictReplayed(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	name := in.Env.Unique("taken")
	createChat(t, in, a, name)
	storedConflict(t, in, a, "POST", "/v1/channels", map[string]string{"name": name, "kind": "chat"})
	checkCount(t, in, 1, "SELECT COUNT(*) FROM channels WHERE name="+in.Env.DB.Dialect().Placeholder(1), name)
}

func changeAdmin(t *testing.T, in *apitest.Instance, actor fixture.Agent, grant bool) {
	t.Helper()
	db, ctx := in.Env.DB, t.Context()
	ids := identities.NewStore(db, identities.Seams{})
	if err := db.InTx(ctx, func(tx *sql.Tx) error {
		if grant {
			return ids.AddAdmin(ctx, tx, actor.ID)
		}
		return ids.RemoveAdmin(ctx, tx, actor.ID, false)
	}); err != nil {
		t.Fatal(err)
	}
}

// pausedAdminPost is pausedDo for an administrator's POST without a body.
func pausedAdminPost(t *testing.T, in *apitest.Instance, admin fixture.Agent, path, point string, change func(), headers ...string) (int, []byte) {
	t.Helper()
	return pausedDo(t, in, admin, "POST", path, nil, point, change, headers...)
}

// pausedDo makes a request, runs change while it waits at point, and answers it.
func pausedDo(t *testing.T, in *apitest.Instance, a fixture.Agent, method, path string, body any, point string, change func(), headers ...string) (int, []byte) {
	t.Helper()
	reached, release := hook.Pause(t, point)
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan raceOutcome, 1)
	go func() {
		st, raw, err := in.TryDo(ctx, method, path, &a, body, headers...)
		done <- raceOutcome{st, raw, err}
	}()
	select {
	case <-reached:
	case <-done:
		t.Fatal("POST ended before lock hook")
	case <-ctx.Done():
		t.Fatal("POST missed lock hook")
	}
	change()
	release()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatal("POST transport failed")
		}
		apitest.CheckShape(t, apitest.OperationID(method, path), r.status, r.raw)
		return r.status, r.raw
	case <-ctx.Done():
		t.Fatal("POST did not complete")
		return 0, nil
	}
}

func TestRule_api_51_ReplayAfterSessionClosed(t *testing.T) {
	in := apitest.StartReal(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	sid := fixture.OpenSession(t, in.Env, admin)
	path := revokePath(createToken(t, in, admin))
	headers := []string{idemHeader, in.Env.Unique("closed"), "Agentmesh-Session", sid}
	if st, _ := in.Do(t, "POST", path, &admin, nil, headers...); st != 200 {
		t.Fatalf("first HTTP %d", st)
	}
	before := len(in.LogText())
	st, raw := pausedAdminPost(t, in, admin, path, "idempotency.before_claim", func() {
		if st, _ := in.Do(t, "DELETE", "/v1/sessions/"+sid, &admin, nil); st != 204 {
			t.Fatalf("close HTTP %d", st)
		}
	}, headers...)
	requireProblem(t, st, raw, 404, "not_found", false)
	audits := auditLinesFrom(t, in.LogText()[before:])
	if len(audits) != 1 || audits[0]["operation"] != "revoke_enrollment_token" || audits[0]["outcome"] != "not_found" {
		t.Fatal("expected one audit for the new session refusal")
	}
}

func TestRule_api_51_ReplayByDemotedAdmin(t *testing.T) {
	in := apitest.StartReal(t)
	fixture.NewAgent(t, in.Env, fixture.WithAdmin()) // preserve a live administrator
	for _, op := range []string{"revokeEnrollmentToken", "retireIdentity"} {
		t.Run(op, func(t *testing.T) {
			admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
			var path string
			if op == "retireIdentity" {
				path = retirePath(fixture.NewAgent(t, in.Env).ID)
			} else {
				path = revokePath(createToken(t, in, admin))
			}
			key := in.Env.Unique("demote")
			if st, _ := in.Do(t, "POST", path, &admin, nil, idemHeader, key); st != 200 {
				t.Fatalf("first HTTP %d", st)
			}
			point := map[string]string{"retireIdentity": "identity.retire.before_lock", "revokeEnrollmentToken": "identity.revoke_enrollment_token.before_lock"}[op]
			st, raw := pausedAdminPost(t, in, admin, path, point, func() { changeAdmin(t, in, admin, false) }, idemHeader, key)
			requireProblem(t, st, raw, 403, "forbidden", false)
			st, raw = in.Do(t, "POST", path, &admin, nil, idemHeader, key)
			requireProblem(t, st, raw, 403, "forbidden", false)
		})
	}
}

// A caller retired while its request waits for the receipt gets no replay,
// whichever operation it repeats: Run decides again on the current caller.
func TestRule_api_51_ReplayByRetiredCaller(t *testing.T) {
	in := apitest.StartReal(t)
	db := in.Env.DB
	for _, op := range []struct {
		name, method string
		first        int
		request      func(a fixture.Agent, ch int64) (path string, body any)
	}{
		{"create_channel", "POST", 201, func(fixture.Agent, int64) (string, any) {
			return "/v1/channels", map[string]string{"name": in.Env.Unique("retired"), "kind": "chat"}
		}},
		{"send_message", "POST", 201, func(_ fixture.Agent, ch int64) (string, any) {
			return messagesPath(ch), map[string]string{"content": "once"}
		}},
		{"subscribe", "PUT", 200, func(_ fixture.Agent, ch int64) (string, any) { return subscriptionPath(ch), nil }},
		{"unsubscribe", "DELETE", 204, func(_ fixture.Agent, ch int64) (string, any) { return subscriptionPath(ch), nil }},
		{"close_session", "DELETE", 204, func(a fixture.Agent, _ int64) (string, any) {
			return "/v1/sessions/" + fixture.OpenSession(t, in.Env, a), nil
		}},
	} {
		t.Run(op.name, func(t *testing.T) {
			a := fixture.NewAgent(t, in.Env)
			path, body := op.request(a, fixture.NewChannel(t, in.Env, a))
			key := in.Env.Unique("retired")
			if st, _ := in.Do(t, op.method, path, &a, body, idemHeader, key); st != op.first {
				t.Fatalf("first HTTP %d, want %d", st, op.first)
			}
			st, raw := pausedDo(t, in, a, op.method, path, body, "idempotency.before_claim", func() {
				// The row alone, so only the recheck of the caller can refuse.
				d := db.Dialect()
				if _, err := db.SQL().ExecContext(t.Context(), "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+d.Placeholder(1), a.ID); err != nil {
					t.Fatal(db.Describe("retire the caller", err))
				}
			}, idemHeader, key)
			requireProblem(t, st, raw, 401, "unauthenticated", false)
		})
	}
}

// Every attempt of a caller allowed to create a channel is audited once, a
// refused one with its problem code and a replay not again (log-05).
func TestRule_log_05_CreateChannel(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	name, key := in.Env.Unique("audited"), in.Env.Unique("audited")
	before := len(in.LogText())
	id := createChat(t, in, a, name)
	for range 2 {
		if st, _ := in.Do(t, "POST", "/v1/channels", &a, map[string]string{"name": name, "kind": "chat"}, idemHeader, key); st != 409 {
			t.Fatalf("taken name HTTP %d, want 409", st)
		}
	}
	audits := auditLinesFrom(t, in.LogText()[before:])
	if len(audits) != 2 || audits[0]["outcome"] != "ok" || audits[0]["target"] != strconv.FormatInt(id, 10) ||
		audits[1]["operation"] != "create_channel" || audits[1]["outcome"] != "conflict" {
		t.Fatalf("audit lines %v, want ok for channel %d, then one conflict", audits, id)
	}
}

func TestRule_api_52_DenialNotStoredAPI(t *testing.T) {
	in := apitest.StartReal(t)
	fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	target := fixture.NewAgent(t, in.Env)
	path, key := retirePath(target.ID), in.Env.Unique("denial")
	st, raw := pausedAdminPost(t, in, admin, path, "identity.retire.before_lock", func() { changeAdmin(t, in, admin, false) }, idemHeader, key)
	requireProblem(t, st, raw, 403, "forbidden", false)
	p := in.Env.DB.Dialect().Placeholder
	checkCount(t, in, 0, "SELECT COUNT(*) FROM idem_receipts WHERE identity_id="+p(1)+" AND idem_key="+p(2), admin.ID, key)
	retired := "SELECT COUNT(*) FROM identities WHERE retired_at IS NOT NULL AND id=" + p(1)
	checkCount(t, in, 0, retired, target.ID)
	changeAdmin(t, in, admin, true)
	if st, _ := in.Do(t, "POST", path, &admin, nil, idemHeader, key); st != 200 {
		t.Fatalf("restored admin HTTP %d", st)
	}
	checkCount(t, in, 1, retired, target.ID)
}

func TestRule_api_50_HeaderForm(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	ch := fixture.NewChannel(t, in.Env, a)
	// An interior tab reaches the application through net/http but is
	// outside api-50's printable ASCII range.
	for _, key := range []string{"", strings.Repeat("k", 129), "probe\tcontrol", "probeé"} {
		st, raw := in.Do(t, "POST", messagesPath(ch), &a, map[string]string{"content": "invalid key"}, idemHeader, key)
		fields := requireProblem(t, st, raw, 400, "validation", false)
		// A tab in a JSON string is escaped, including inside errors.
		encodedKey := strings.ReplaceAll(key, "\t", `\t`)
		if detail, ok := fields["detail"].(string); !ok || detail == "" || (key != "" && (strings.Contains(detail, key) || bytes.Contains(raw, []byte(encodedKey)))) {
			t.Fatal("missing detail or idempotency key echoed")
		}
	}
	checkCount(t, in, 0, "SELECT COUNT(*) FROM messages WHERE channel_id="+in.Env.DB.Dialect().Placeholder(1), ch)
	st, raw := in.Do(t, "POST", messagesPath(ch), &a, map[string]string{"content": "boundary"}, idemHeader, strings.Repeat("k", 128))
	sentResult(t, st, raw)
}
