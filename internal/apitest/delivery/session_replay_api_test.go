//go:build apitest

package delivery

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

func channelWithGrant(name string, grantee int64) map[string]any {
	return map[string]any{"kind": "chat", "name": "general/" + name, "acl": []any{map[string]any{"identity": grantee, "permissions": []string{"read"}}}}
}

func TestSession_NamedWriteReplays(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	v := openSession(t, in, a, nil, 201)
	ch := fixture.NewChannel(t, in.Env, a)
	type write struct {
		method, path, key string
		body              any
		want              int
	}
	writes := []write{
		{"POST", "/v1/channels", "create", channelWithGrant(in.Env.Unique("named"), a.ID), 201},
		{"PUT", subPath(ch), "subscribe", nil, 200},
		{"POST", fmt.Sprintf("/v1/channels/%d/messages", ch), "send", map[string]string{"content": "once"}, 201},
		{"DELETE", subPath(ch), "unsubscribe", nil, 204},
	}
	call := func(w write) (int, []byte) {
		return in.Do(t, w.method, w.path, &a, w.body, "Agentmesh-Session", v.Id, "Idempotency-Key", w.key)
	}
	renewals := hook.Count(t, "delivery.resolve_session")
	for _, w := range writes {
		for _, phase := range []string{"first", "replay"} {
			setAPILease(t, in, v, 10*time.Second)
			before := readAPILease(t, in, v)
			prior := renewals()
			status, _ := call(w)
			if n := renewals() - prior; n != 1 {
				t.Errorf("%s %s made %d renewal calls, want 1", w.key, phase, n)
			}
			if status != w.want || !readAPILease(t, in, v).After(before) {
				t.Fatalf("%s %s HTTP %d, want %d and a renewed lease", w.key, phase, status, w.want)
			}
		}
		setAPILease(t, in, v, -time.Minute)
		status, raw := call(w)
		expectSubProblem(t, in, status, raw, 409, "session_lapsed")
	}
	// The old receipts remain stored. A fresh authorization must precede
	// their lookup, and a failed access check must not renew the lease.
	setAPILease(t, in, v, 20*time.Second)
	before := readAPILease(t, in, v)
	if err := channels.SetACLForTest(t.Context(), in.Env.DB, ch, nil); err != nil {
		t.Fatal(err)
	}
	prior := renewals()
	for _, w := range writes[1:] {
		status, raw := call(w)
		expectSubProblem(t, in, status, raw, 404, "not_found")
	}
	if renewals() != prior || !readAPILease(t, in, v).Equal(before) {
		t.Fatal("revoked replay renewed the lease")
	}
}

// Whether a grantee read is necessary must not change what an invalid
// session reveals. Compare the complete problem apart from its request ID.
func TestSession_PreflightMatchesRenewal(t *testing.T) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	b := fixture.NewAgent(t, in.Env)
	v := openSession(t, in, a, nil, 201)
	foreign := openSession(t, in, b, nil, 201)
	setAPILease(t, in, v, -time.Minute)
	compare := func(id string, status int, code string) {
		t.Helper()
		var base map[string]any
		for _, grants := range []bool{false, true} {
			body := channelWithGrant(in.Env.Unique("grant"), 999999999)
			if !grants {
				delete(body, "acl")
			}
			st, raw := in.Do(t, "POST", "/v1/channels", &a, body, "Agentmesh-Session", id)
			expectSubProblem(t, in, st, raw, status, code)
			var problem map[string]any
			if err := json.Unmarshal(raw, &problem); err != nil {
				t.Fatal(err)
			}
			delete(problem, "request_id")
			if base != nil && !reflect.DeepEqual(base, problem) {
				t.Error("grant preparation changed session error")
			}
			base = problem
		}
	}
	compare("999999999", 404, "not_found")
	compare(foreign.Id, 404, "not_found")
	compare(v.Id, 409, "session_lapsed")
	setAPILease(t, in, v, 20*time.Second)
	if status, _ := in.Do(t, "DELETE", sessionsPath+"/"+v.Id, &a, nil); status != 204 {
		t.Fatalf("close HTTP %d", status)
	}
	compare(v.Id, 404, "not_found")
}

func TestSession_ChangedDuringGrantChecks(t *testing.T) {
	const (
		closed  = "closed before create"
		lapsed  = "lapsed before replay"
		retired = "retired before replay"
	)
	for _, mode := range []string{closed, lapsed, retired} {
		t.Run(mode, func(t *testing.T) {
			in := apitest.StartReal(t)
			a := fixture.NewAgent(t, in.Env)
			v := openSession(t, in, a, nil, 201)
			name := in.Env.Unique("grant")
			grantee := a.ID
			if mode == retired {
				// The grant must stay valid so we exercise the locked renewal.
				grantee = fixture.NewAgent(t, in.Env).ID
			}
			body := channelWithGrant(name, grantee)
			headers := []string{"Agentmesh-Session", v.Id, "Idempotency-Key", "grant-race"}
			if mode != closed {
				if st, _ := in.Do(t, "POST", "/v1/channels", &a, body, headers...); st != 201 {
					t.Fatalf("first create HTTP %d", st)
				}
			}
			setAPILease(t, in, v, 20*time.Second)
			before := readAPILease(t, in, v)
			claims := hook.Count(t, "idempotency.before_claim")
			reached, release := hook.Pause(t, "chat.create_channel.after_session_check")
			defer release()
			var st int
			var raw []byte
			done := make(chan error, 1)
			go func() {
				var err error
				st, raw, err = in.TryDo(t.Context(), "POST", "/v1/channels", &a, body, headers...)
				done <- err
			}()
			select {
			case <-reached:
			case err := <-done:
				t.Fatalf("returned before grantee lookup, HTTP %d err=%v", st, err)
			case <-time.After(15 * time.Second):
				t.Fatal("no preflight")
			}
			if !readAPILease(t, in, v).Equal(before) {
				t.Fatal("preflight changed the lease")
			}
			db := in.Env.DB
			switch mode {
			case retired:
				d := db.Dialect()
				if _, err := db.SQL().ExecContext(t.Context(), "UPDATE identities SET retired_at="+d.Now()+" WHERE id="+d.Placeholder(1), a.ID); err != nil {
					t.Fatal(err)
				}
			case lapsed:
				setAPILease(t, in, v, -time.Minute)
			default:
				if status, _ := in.Do(t, "DELETE", sessionsPath+"/"+v.Id, &a, nil); status != 204 {
					t.Fatalf("close HTTP %d", status)
				}
			}
			release()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if n := claims(); n != 0 {
				t.Fatalf("invalid session reached receipt claim %d times", n)
			}
			switch mode {
			case retired:
				expectSubProblem(t, in, st, raw, 401, "unauthenticated")
				if !readAPILease(t, in, v).Equal(before) {
					t.Fatal("retired caller renewed lease")
				}
				return
			case lapsed:
				expectSubProblem(t, in, st, raw, 409, "session_lapsed")
				return
			}
			expectSubProblem(t, in, st, raw, 404, "not_found")
			var n int
			if err := db.SQL().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM channels WHERE name="+db.Dialect().Placeholder(1), "general/"+name).Scan(&n); err != nil || n != 0 {
				t.Fatalf("channel created after close, rows=%d err=%v", n, err)
			}
		})
	}
}
