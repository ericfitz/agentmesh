package bus

import (
	"context"
	"fmt"
	"testing"
	"time"

	ab2bus "github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/dbtest"
	"github.com/ericfitz/agentmesh/internal/server/cmd"
)

// TestReplicasDrain is the issue #36 replica check (Definition of Done D):
// a replica that drains, or is forced out by a second signal in the middle of
// a drain, loses no message and delivers none twice, because the cursor and
// the acknowledged mark live in the database and the clients re-arm against
// the other replica. Run on both engines; `agentmesh-server` is started
// through cmd.Run exactly as the binary does, with the second signal injected
// through cmd.WithAbort.
func TestReplicasDrain(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		st, _, dsn := openStoreDSN(t, e)
		trust := serverTrust(t, st).Sets()

		b := startReplica(t, ctx, "B", e, dsn, trust...)
		pat, sam := newReplicaWho(t, "pat"), newReplicaWho(t, "sam")
		b.register(t, ctx, pat)
		b.register(t, ctx, sam)
		_, patB := b.login(t, ctx, pat)
		_, samB := b.login(t, ctx, sam)
		if _, err := patB.CreateChannel(ctx, ab2bus.CreateChannelInput{Name: "dev"}); err != nil {
			t.Fatal(err)
		}
		if err := patB.Subscribe(ctx, ab2bus.SubscribeInput{Channel: "dev"}); err != nil {
			t.Fatal(err)
		}
		session, err := patB.Open(ctx, ab2bus.OpenSessionInput{Hint: "pat"})
		if err != nil {
			t.Fatal(err)
		}
		send := func(content string) {
			t.Helper()
			if _, err := samB.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: content}); err != nil {
				t.Fatalf("send %q: %v", content, err)
			}
		}
		// drainInbox reads and acknowledges everything pending through bus.
		drainInbox := func(bus ab2bus.Bus) []string {
			t.Helper()
			var got []string
			ack := ""
			for range 5 {
				r, err := bus.Receive(ctx, ab2bus.ReceiveInput{Session: session.ID, Ack: ack})
				if err != nil {
					t.Fatalf("receive: %v", err)
				}
				for _, m := range r.Messages {
					got = append(got, m.Content)
				}
				if len(r.Messages) == 0 {
					return got
				}
				ack = r.Batch
			}
			t.Fatal("receive never came back empty")
			return nil
		}
		// startA starts a replica whose first signal is aCancel and whose
		// second is closing abort.
		startA := func(name string, delay int) (*replica, context.CancelFunc, chan struct{}) {
			actx, acancel := context.WithCancel(ctx)
			abort := make(chan struct{})
			r := startReplica(t, cmd.WithAbort(actx, abort), name, e, dsn,
				append([]string{"-set", fmt.Sprintf("shutdown_delay_seconds=%d", delay), "-set", "shutdown_timeout_seconds=10"}, trust...)...)
			return r, acancel, abort
		}
		exit := func(r *replica, bound time.Duration) int {
			t.Helper()
			select {
			case code := <-r.done:
				return code
			case <-time.After(bound):
				t.Fatalf("replica %s did not exit within %v; stderr %q", r.name, bound, r.stderr.String())
				return -1
			}
		}

		// A clean drain: the watch armed on A ends empty (not an error) once the
		// drain starts, A exits 0, and the client re-arms on B and gets m2.
		t.Run("clean-drain", func(t *testing.T) {
			a, acancel, _ := startA("A1", 1)
			_, patA := a.login(t, ctx, pat)
			send("m1")
			if got := drainInbox(patA); fmt.Sprint(got) != "[m1]" {
				t.Fatalf("through A: %v, want [m1]", got)
			}
			out := make(chan watchOutcome, 1)
			go func() {
				res, err := patA.Watch(ctx, ab2bus.WatchInput{Session: session.ID, Timeout: 5 * time.Second})
				out <- watchOutcome{res, err, time.Now()}
			}()
			waitWatchRegistered(t, ctx, st, session.ID, "")
			start := time.Now()
			acancel()
			select {
			case o := <-out:
				if o.err != nil || o.res.Woke {
					t.Fatalf("watch on the draining replica = %+v, %v; want an empty answer", o.res, o.err)
				}
				if d := o.at.Sub(start); d > 4*time.Second {
					t.Fatalf("the watch ended %v after the signal, want within delay + 3 s", d)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the watch on the draining replica did not end")
			}
			if code := exit(a, 10*time.Second); code != 0 {
				t.Fatalf("clean drain exit %d, want 0; stderr %q", code, a.stderr.String())
			}
			// The client re-arms against the Service, which now routes to B.
			send("m2")
			res, err := patB.Watch(ctx, ab2bus.WatchInput{Session: session.ID, Timeout: 5 * time.Second})
			if err != nil || !res.Woke {
				t.Fatalf("re-armed watch on B = %+v, %v", res, err)
			}
			if got := drainInbox(patB); fmt.Sprint(got) != "[m2]" {
				t.Fatalf("through B: %v, want [m2] exactly once", got)
			}
		})

		// A replica forced out mid-drain: the second signal ends it with exit 1,
		// the messages sent during its delay and after its first signal are all
		// delivered once through the other replica and through a restart.
		t.Run("forced-mid-drain", func(t *testing.T) {
			a, acancel, abort := startA("A2", 30)
			send("m3")
			acancel() // first signal: the 30 s delay starts
			if code, _ := healthStatus(t, a.base); code != 503 {
				// The signal is asynchronous: allow a moment.
				deadline := time.Now().Add(3 * time.Second)
				for code != 503 && time.Now().Before(deadline) {
					time.Sleep(20 * time.Millisecond)
					code, _ = healthStatus(t, a.base)
				}
				if code != 503 {
					t.Fatalf("health on the draining replica = %d, want 503", code)
				}
			}
			send("m4") // sent during the delay; A still serves, B takes it too
			start := time.Now()
			close(abort) // second signal
			if code := exit(a, 12*time.Second); code != 1 {
				t.Fatalf("forced exit code %d, want 1; stderr %q", code, a.stderr.String())
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Fatalf("the forced exit took %v", d)
			}
			// The restarted replica and B both see the same, complete inbox.
			c := startReplica(t, ctx, "C", e, dsn, trust...)
			_, patC := c.login(t, ctx, pat)
			got := drainInbox(patC)
			if fmt.Sprint(got) != "[m3 m4]" {
				t.Fatalf("through the restarted replica: %v, want [m3 m4] once each, in order", got)
			}
			if again := drainInbox(patB); len(again) != 0 {
				t.Fatalf("through B after the restart's ack: %v, want nothing (no double delivery)", again)
			}
		})
	})
}

// healthStatus is the status of GET /v1/health at base.
func healthStatus(t *testing.T, base string) (int, string) {
	t.Helper()
	resp, err := tcpClient(t).Get(base + "/v1/health")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, ""
}
