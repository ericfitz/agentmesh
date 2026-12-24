//go:build apitest

package delivery

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

func subPath(ch int64) string { return fmt.Sprintf("/v1/channels/%d/subscription", ch) }

func expectSubProblem(t testing.TB, in *apitest.Instance, status int, raw []byte, want int, code string) {
	t.Helper()
	got, retry, _, err := in.TryProblem(raw)
	if err != nil {
		t.Fatalf("got HTTP %d, %v, want non-retryable HTTP %d %s", status, err, want, code)
		return
	}
	if status != want || got != code || retry {
		if !slices.Contains(problem.Codes(), problem.Code(got)) {
			got = "<unknown>"
		}
		t.Fatalf("got HTTP %d %s retryable=%t (%d bytes), want non-retryable HTTP %d %s", status, got, retry, len(raw), want, code)
	}
}

func TestRule_delivery_45_SubscriptionCap(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	var first api.Subscription
	for i := range 10 {
		ch := fixture.NewChannel(t, in.Env, a)
		var row api.Subscription
		if status := in.JSON(t, "PUT", subPath(ch), &a, nil, &row); status != 200 || row.Channel != ch {
			t.Fatalf("subscription %d: status %d, row %+v", i+1, status, row)
		}
		if i == 0 {
			first = row
		}
	}
	var again api.Subscription
	if status := in.JSON(t, "PUT", subPath(first.Channel), &a, map[string]string{"from": "oldest"}, &again); status != 200 || again != first {
		t.Fatalf("repeat at limit: status %d, got %+v, want %+v", status, again, first)
	}
	// Even at the limit, access failures must reveal no new channel.
	hidden := fixture.NewChannel(t, in.Env, a)
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, hidden, nil); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []int64{hidden, 9007199254740991} {
		status, raw := in.Do(t, "PUT", subPath(ch), &a, nil)
		expectSubProblem(t, in, status, raw, 404, "not_found")
	}
	// An existing subscription at the limit cannot bypass a lost read.
	writeOnly, err := channels.CreationEntry(a.ID, "", []string{"write"})
	if err != nil {
		t.Fatal(err)
	}
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, first.Channel, []access.Entry{writeOnly}); err != nil {
		t.Fatal(err)
	}
	denied, problem := in.Do(t, "PUT", subPath(first.Channel), &a, nil)
	expectSubProblem(t, in, denied, problem, 403, "forbidden")
	// A rejected write with a key stays a conflict after a slot is freed.
	const key = "ef3bbb70-7c4a-4b30-b139-201a9fc1ab89"
	next := fixture.NewChannel(t, in.Env, a)
	status, raw := in.Do(t, "PUT", subPath(next), &a, nil, "Idempotency-Key", key)
	expectSubProblem(t, in, status, raw, 409, "conflict")
	if status, _ := in.Do(t, "DELETE", subPath(first.Channel), &a, nil); status != 204 {
		t.Fatalf("unsubscribe at limit: %d", status)
	}
	status, raw = in.Do(t, "PUT", subPath(next), &a, nil, "Idempotency-Key", key)
	expectSubProblem(t, in, status, raw, 409, "conflict")
	if status := in.JSON(t, "PUT", subPath(next), &a, nil, &again); status != 200 || again.Channel != next {
		t.Fatalf("new subscription: status %d, row %+v", status, again)
	}
}

func TestSubscriptionCap_ReplicaSettings(t *testing.T) {
	// Both replicas share the rows. Each uses its own limit on additions.
	limit := 1
	first, second := apitest.StartRealPair(t, func(c *config.Config) {
		c.MaxSubscriptionsPerIdentity = limit
		limit++
	})
	a := fixture.NewAgent(t, first.Env, fixture.WithAdmin())
	x, y := fixture.NewChannel(t, first.Env, a), fixture.NewChannel(t, first.Env, a)
	if status, _ := first.Do(t, "PUT", subPath(x), &a, nil); status != 200 {
		t.Fatalf("first subscribe: %d", status)
	}
	status, raw := first.Do(t, "PUT", subPath(y), &a, nil)
	expectSubProblem(t, first, status, raw, 409, "conflict")
	if status, _ := second.Do(t, "PUT", subPath(y), &a, nil); status != 200 {
		t.Fatalf("second subscribe: %d", status)
	}
	if status, _ := first.Do(t, "PUT", subPath(y), &a, nil); status != 200 {
		t.Fatalf("repeat over limit: %d", status)
	}
}

func TestRule_delivery_11_NeedsRead(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	write, err := channels.CreationEntry(a.ID, "", []string{"write"})
	if err != nil {
		t.Fatal(err)
	}
	ch := fixture.NewChannel(t, in.Env, a, write)
	status, raw := in.Do(t, "PUT", subPath(ch), &a, map[string]string{"from": "now"})
	expectSubProblem(t, in, status, raw, 403, "forbidden")
	var detail struct{ Detail string }
	if err := json.Unmarshal(raw, &detail); err != nil || !strings.Contains(detail.Detail, "read") {
		t.Fatalf("missing read: %s", apitest.Redact(raw))
	}
}

func TestRule_access_15_Unsubscribe(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	ch := fixture.NewChannel(t, in.Env, a)
	path := subPath(ch)
	var sub api.Subscription
	const key = "7ac46ad2-7999-4d84-9cc3-7a401cc8a8de"
	if status := in.JSON(t, "PUT", path, &a, nil, &sub, "Idempotency-Key", key); status != 200 || sub.Channel != ch || time.Time(sub.CreatedAt).IsZero() {
		t.Fatalf("subscribe %d %+v", status, sub)
	}
	var replay api.Subscription
	if status := in.JSON(t, "PUT", path, &a, nil, &replay, "Idempotency-Key", key); status != 200 || replay != sub {
		t.Fatalf("replay %d %+v, want %+v", status, replay, sub)
	}
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, ch, nil); err != nil {
		t.Fatal(err)
	}
	// Even a stored receipt must not bypass the current permission check.
	status, raw := in.Do(t, "PUT", path, &a, nil, "Idempotency-Key", key)
	expectSubProblem(t, in, status, raw, 404, "not_found")
	status, raw = in.Do(t, "DELETE", path, &a, nil)
	if status != 204 || len(raw) != 0 {
		t.Fatalf("unsubscribe: %d %s", status, apitest.Redact(raw))
	}
	status, raw = in.Do(t, "DELETE", path, &a, nil)
	expectSubProblem(t, in, status, raw, 404, "not_found")
}

func TestRule_channel_09_OwnInbox(t *testing.T) {
	in := apitest.StartReal(t)
	owner := fixture.NewAgent(t, in.Env)
	path := subPath(owner.InboxID)
	for range 2 {
		status, raw := in.Do(t, "DELETE", path, &owner, nil, "Idempotency-Key", "53f16b20-b89b-41f6-8324-e9c2c45c0ea4")
		expectSubProblem(t, in, status, raw, 409, "conflict")
	}
	other := fixture.NewAgent(t, in.Env)
	if status, raw := in.Do(t, "DELETE", path, &other, nil); status != 204 || len(raw) != 0 {
		t.Fatalf("other visible: %d %s", status, apitest.Redact(raw))
	}
	scoped := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, in.Env.Unique("scope"))))
	status, raw := in.Do(t, "DELETE", path, &scoped, nil)
	expectSubProblem(t, in, status, raw, 404, "not_found")
}

func TestSubscribe_AfterCallerRetired(t *testing.T) {
	changeBeforeSubscription(t, "PUT", "subscribe", 0, false)
}
func TestUnsubscribe_AfterCallerRetired(t *testing.T) {
	changeBeforeSubscription(t, "DELETE", "unsubscribe", 1, false)
}

func TestSubscribe_AfterReadRevoked(t *testing.T) {
	changeBeforeSubscription(t, "PUT", "subscribe", 0, true)
}

func changeBeforeSubscription(t *testing.T, method, op string, want int, revoke bool) {
	t.Helper()
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	ch := fixture.NewChannel(t, in.Env, a)
	path := subPath(ch)
	if method == "DELETE" {
		if status, raw := in.Do(t, "PUT", path, &a, map[string]string{"from": "oldest"}); status != 200 {
			t.Fatalf("setup: %d %s", status, apitest.Redact(raw))
		}
	}
	reached, release := hook.Pause(t, "delivery."+op+".before_lock")
	defer release()
	var status int
	var raw []byte
	done := make(chan error, 1)
	go func() {
		var err error
		status, raw, err = in.TryDo(t.Context(), method, path, &a, nil)
		done <- err
	}()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("early result %d %s %v", status, apitest.Redact(raw), err)
	case <-time.After(30 * time.Second):
		t.Fatal("request did not reach lock")
	}
	db := in.Env.DB
	d := db.Dialect()
	p := d.Placeholder
	if revoke {
		if err := channels.SetACLForTest(t.Context(), db, ch, nil); err != nil {
			t.Fatal(err)
		}
	} else {
		// Change only the identity. A stale handler must neither add nor remove a row.
		if _, err := db.SQL().ExecContext(t.Context(), "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+p(1), a.ID); err != nil {
			t.Fatal(err)
		}
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if revoke {
		expectSubProblem(t, in, status, raw, 404, "not_found")
	} else {
		expectSubProblem(t, in, status, raw, 401, "unauthenticated")
	}
	var n int
	if err := db.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM subscriptions WHERE identity_id="+p(1)+" AND channel_id="+p(2), a.ID, ch).Scan(&n); err != nil || n != want {
		t.Fatalf("rows=%d want %d: %v", n, want, err)
	}
}

func TestRule_delivery_12_MemoryChannel(t *testing.T) {
	in := apitest.StartReal(t)
	a, human := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	grant, err := channels.CreationEntry(0, "everyone", []string{"read"})
	if err != nil {
		t.Fatal(err)
	}
	ch := fixture.NewChannel(t, in.Env, a, grant)
	ctx, db := t.Context(), in.Env.DB
	d := db.Dialect()
	p := d.Placeholder
	// Creation of memory channels and human identities is outside this slice.
	// Set their kinds directly and exercise the normal token and ACL lookups.
	if _, err := db.SQL().ExecContext(ctx, "UPDATE channels SET kind='memory' WHERE id="+p(1), ch); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().ExecContext(ctx, "UPDATE identities SET kind='human' WHERE id="+p(1), human.ID); err != nil {
		t.Fatal(err)
	}
	stmt := "INSERT INTO sessions (identity_id,display_name,resume_hash,opened_at,lease_expires_at,next_batch_no,last_acked_batch,watch_generation) VALUES (" + p(1) + "," + p(2) + "," + p(3) + "," + d.Now() + "," + d.NowPlusMillis(p(4)) + ",1,0,0)"
	sid, err := d.InsertReturningID(ctx, db.SQL(), stmt, a.ID, in.Env.Unique("name"), in.Env.Unique("hash"), time.Hour.Milliseconds())
	if err != nil {
		t.Fatal(err)
	}
	status, raw := in.Do(t, "PUT", subPath(ch), &a, nil)
	expectSubProblem(t, in, status, raw, 400, "validation")
	var count int
	if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM subscriptions WHERE identity_id="+p(1)+" AND channel_id="+p(2), a.ID, ch).Scan(&count); err != nil || count != 0 {
		t.Fatalf("agent subscriptions=%d, %v", count, err)
	}
	if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM cursors WHERE session_id="+p(1), sid).Scan(&count); err != nil || count != 0 {
		t.Fatalf("agent cursors=%d, %v", count, err)
	}
	var result api.Subscription
	if status := in.JSON(t, "PUT", subPath(ch), &human, nil, &result); status != 200 || result.Channel != ch {
		t.Fatalf("human: %d %+v", status, result)
	}
}
