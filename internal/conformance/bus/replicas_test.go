package bus

import (
	"bytes"
	"context"
	"crypto"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/pki"
	"github.com/ericfitz/agentmesh/internal/provenance"
	"github.com/ericfitz/agentmesh/internal/testkit"
	"github.com/ericfitz/agentmesh/internal/trust"

	"github.com/ericfitz/agentmesh/internal/auth/assertion"
	"github.com/ericfitz/agentmesh/internal/auth/keys"
	"github.com/ericfitz/agentmesh/internal/auth/token"
	ab2bus "github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/bus/remote"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/core/identities"
	"github.com/ericfitz/agentmesh/internal/core/maintenance"
	"github.com/ericfitz/agentmesh/internal/dbtest"
	"github.com/ericfitz/agentmesh/internal/gen"
	"github.com/ericfitz/agentmesh/internal/server"
	"github.com/ericfitz/agentmesh/internal/server/cmd"
	ab2store "github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/trusttest"
)

const replicaIssuer = "http://agentmesh.test"

// replicaListeningRE captures address, engine, registration mode, issuer and
// leaf from `agentmesh server listening on ADDR (ENGINE, registration MODE,
// issuer URL, leaf THUMBPRINT until TIME)`. The issuer here has no port, unlike
// auth_test.go's.
var replicaListeningRE = regexp.MustCompile(`listening on (\S+) \((\w+), registration (\w+), issuer (\S+), leaf (\S+) until (\S+)\)`)

// replica is one `agentmesh server` started through cmd.Run.
type replica struct {
	name           string
	stdout, stderr testkit.LockedBuffer
	done           chan int
	base           string // http://127.0.0.1:port
	mode, issuer   string
	leaf           string
	client         *gen.ClientWithResponses
}

// startReplica runs the real server command over the database at dsn and
// waits for its listening line.
func startReplica(t *testing.T, ctx context.Context, name string, e dbtest.Engine, dsn string, extra ...string) *replica {
	t.Helper()
	r := &replica{name: name, done: make(chan int, 1)}
	storeFlag := "-sqlite"
	if e.Name == "postgres" {
		storeFlag = "-postgres"
	}
	args := []string{"-listen", "127.0.0.1:0", storeFlag, dsn, "-registration", "open",
		"-set", "issuer=" + replicaIssuer, "-set", "watch_merge_seconds=1", "-set", "watch_max_seconds=5",
		"-set", "shutdown_delay_seconds=0"} // these tests cancel and expect Run back within 5 s
	args = append(args, extra...)
	go func() { r.done <- cmd.Run(ctx, args, nil, &r.stdout, &r.stderr) }()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if m := replicaListeningRE.FindStringSubmatch(r.stdout.String()); m != nil {
			r.base = "http://" + m[1]
			r.mode, r.issuer, r.leaf = m[3], m[4], m[5]
			break
		}
		select {
		case code := <-r.done:
			t.Fatalf("replica %s exited %d before listening; stdout %q stderr %q", name, code, r.stdout.String(), r.stderr.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("replica %s: no listening line; stdout %q stderr %q", name, r.stdout.String(), r.stderr.String())
		}
	}
	var err error
	if r.client, err = gen.NewClientWithResponses(r.base, gen.WithHTTPClient(tcpClient(t))); err != nil {
		t.Fatal(err)
	}
	return r
}

// clientWith is a client for r carrying bearer.
func (r *replica) clientWith(t *testing.T, bearer string) *gen.ClientWithResponses {
	t.Helper()
	c, err := gen.NewClientWithResponses(r.base, gen.WithRequestEditorFn(remote.WithBearer(bearer)), gen.WithHTTPClient(tcpClient(t)))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// replicaWho is an identity of the replicas test.
type replicaWho struct {
	name string
	key  crypto.Signer
}

func newReplicaWho(t *testing.T, name string) *replicaWho {
	t.Helper()
	k, err := keys.Generate(keys.EdDSA)
	if err != nil {
		t.Fatal(err)
	}
	return &replicaWho{name: name, key: k}
}

// assertionFor signs a fresh assertion for the shared issuer's token endpoint.
func (w *replicaWho) assertionFor(t *testing.T) string {
	t.Helper()
	kid, err := keys.KID(w.key.Public())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := assertion.Sign(assertion.Input{Identity: w.name, Audience: replicaIssuer, Key: w.key, KID: kid, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// register registers w through r (registration is open).
func (r *replica) register(t *testing.T, ctx context.Context, w *replicaWho) {
	t.Helper()
	res, err := remote.Register(ctx, r.client, w.name, w.key.Public(), "")
	if err != nil || !res.Created {
		t.Fatalf("Register %s through %s = %+v, %v", w.name, r.name, res, err)
	}
}

// login exchanges a fresh assertion of w through r; any replica accepts the
// bearer.
func (r *replica) login(t *testing.T, ctx context.Context, w *replicaWho) (string, *remote.Bus) {
	t.Helper()
	at, err := remote.Token(ctx, r.client, w.assertionFor(t))
	if err != nil {
		t.Fatalf("token for %s through %s: %v", w.name, r.name, err)
	}
	return at.Token, remote.New(r.clientWith(t, at.Token))
}

// waitWatchRegistered blocks until a watch has registered on the session (its
// watch id is set and differs from prev, the id seen before; "" for none) and
// returns that id. A fixed sleep alone is not enough: a loaded host can run
// the send before the Watch request reaches the server, and the watch's first
// peek then finds the message and returns at once, which passes the wake leaf
// even with the NOTIFY removed (scripts/check-gates-selftest.sh block
// notify-append-removed flaked on exactly this). The caller still sleeps a
// beat after this so the watch is past its first peek and waiting on hints.
func waitWatchRegistered(t *testing.T, ctx context.Context, st ab2store.Store, session, prev string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var id string
		err := st.Read(ctx, func(ctx context.Context, tx ab2store.Tx) error {
			sess, err := tx.Session(ctx, session)
			if err == nil {
				id = sess.WatchID
			}
			return err
		})
		if err != nil {
			t.Fatalf("reading session %s: %v", session, err)
		}
		if id != "" && id != prev {
			return id
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no new watch registered on session %s within 10 s", session)
	return ""
}

// watchOutcome is the result of a watch armed in a goroutine.
type watchOutcome struct {
	res ab2bus.WatchResult
	err error
	at  time.Time
}

// TestReplicasWake is the Milestone 7 exit criterion (spec section 10): two
// `agentmesh server` replicas over one database deliver and wake correctly.
// The leaves that need a NOTIFY (3 and 5) exist on postgres only: two servers
// over one SQLite file share no hints (Milestone 4 choice 14), so on sqlite
// they could only wait for nothing to happen, which no defect can fail. That
// limitation stays pinned by Milestone 4's TestWatchWakesAcrossProcesses and
// TestWatchReplacedAcrossProcesses; local multi-process mode is the Milestone
// 6 client's polling. Block notify-append-removed of
// scripts/check-gates-selftest.sh breaks this test.
func TestReplicasWake(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		st, _, dsn := openStoreDSN(t, e)
		trust := serverTrust(t, st).Sets()

		a := startReplica(t, ctx, "A", e, dsn, trust...)
		b := startReplica(t, ctx, "B", e, dsn, trust...)
		stopped := false
		stop := func() {
			if stopped {
				return
			}
			stopped = true
			cancel()
			for _, r := range []*replica{a, b} {
				select {
				case code := <-r.done:
					if code != 0 {
						t.Errorf("replica %s: Run returned %d after cancel, want 0; stderr %q", r.name, code, r.stderr.String())
					}
				case <-time.After(5 * time.Second):
					t.Errorf("replica %s: Run did not return within 5 s of cancel", r.name)
				}
			}
		}
		defer stop()

		for _, r := range []*replica{a, b} {
			if r.mode != "open" || r.issuer != replicaIssuer {
				t.Errorf("replica %s: registration %q issuer %q, want open and %s", r.name, r.mode, r.issuer, replicaIssuer)
			}
		}
		// Each replica issues a leaf of its own (ADR 0019 section 5, "Server start").
		if a.leaf == b.leaf {
			t.Errorf("both replicas started on the leaf %s", a.leaf)
		}
		if out := a.stdout.String() + b.stdout.String(); strings.Contains(out, "generated signing key") || strings.Contains(out, ", kid ") {
			t.Errorf("a replica printed a line of the retired key set:\nA: %s\nB: %s", a.stdout.String(), b.stdout.String())
		}
		if t.Failed() {
			t.FailNow()
		}

		pat := newReplicaWho(t, "pat")
		sam := newReplicaWho(t, "sam")
		var patBusA, patBusB *remote.Bus

		// (1) The issuer is shared and each replica accepts the other's leaf (choice 8).
		t.Run("shared-key-and-issuer", func(t *testing.T) {
			a.register(t, ctx, pat)
			var bearer string
			bearer, patBusA = a.login(t, ctx, pat)
			status, body := getChannels(t, b.base, bearer)
			if status != http.StatusOK {
				t.Fatalf("GET /v1/channels through B with A's bearer = %d %s, want 200", status, body)
			}
			patBusB = remote.New(b.clientWith(t, bearer))
		})
		if patBusB == nil {
			t.Fatal("pat has no bearer; the remaining subtests cannot run")
		}

		// (1b) An assertion is single-use across replicas (Task 9; Decision
		// (Eric, 2026-10-21), item 4), through the shared assertion_jti table.
		t.Run("assertion-single-use-across-replicas", func(t *testing.T) {
			raw := pat.assertionFor(t)
			if _, err := remote.Token(ctx, a.client, raw); err != nil {
				t.Fatalf("first presentation through A: %v", err)
			}
			_, err := remote.Token(ctx, b.client, raw)
			if err == nil {
				t.Fatal("the same assertion through B was accepted, want 401 assertion replayed")
			}
			codeOf(t, err, ab2bus.CodeUnauthenticated)
			if !strings.Contains(err.Error(), "assertion replayed") {
				t.Fatalf("second presentation through B: %v, want detail containing %q", err, "assertion replayed")
			}
			if _, err := remote.Token(ctx, b.client, pat.assertionFor(t)); err != nil {
				t.Fatalf("a fresh assertion through B: %v", err)
			}
		})

		// (2) A subscription made through one replica is honored by the other.
		var session ab2bus.Session
		t.Run("subscribe-through-b", func(t *testing.T) {
			if _, err := patBusB.CreateChannel(ctx, ab2bus.CreateChannelInput{Name: "dev"}); err != nil {
				t.Fatalf("CreateChannel through B: %v", err)
			}
			if err := patBusB.Subscribe(ctx, ab2bus.SubscribeInput{Channel: "dev"}); err != nil {
				t.Fatalf("Subscribe through B: %v", err)
			}
			var err error
			if session, err = patBusA.Open(ctx, ab2bus.OpenSessionInput{Hint: "pat"}); err != nil {
				t.Fatalf("Open through A: %v", err)
			}
		})
		if session.ID == "" {
			t.Fatal("pat has no session; the remaining subtests cannot run")
		}

		b.register(t, ctx, sam)
		_, samBusB := b.login(t, ctx, sam)
		send := func(content string) time.Time {
			t.Helper()
			at := time.Now()
			if _, err := samBusB.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: content}); err != nil {
				t.Fatalf("sam Send through B: %v", err)
			}
			return at
		}

		// (3) A message sent through B wakes a watch armed on A within the
		// merge window: the NOTIFY crossed the servers. A timeout (5 s) is
		// distinguishable from a wake by the bound.
		var firstWatch string
		if e.Name == "postgres" {
			t.Run("wake-crosses-servers", func(t *testing.T) {
				out := make(chan watchOutcome, 1)
				go func() {
					res, err := patBusA.Watch(ctx, ab2bus.WatchInput{Session: session.ID, Timeout: 5 * time.Second})
					out <- watchOutcome{res, err, time.Now()}
				}()
				firstWatch = waitWatchRegistered(t, ctx, st, session.ID, "")
				time.Sleep(300 * time.Millisecond)
				sent := send("hello")
				select {
				case o := <-out:
					if o.err != nil {
						t.Fatalf("watch on A: %v", o.err)
					}
					if !o.res.Woke || o.res.Count != 1 || fmt.Sprint(o.res.Channels) != "[dev]" {
						t.Fatalf("watch on A = %+v, want woke count 1 channels [dev]", o.res)
					}
					// 4 s, not watch_merge_seconds + 1 s: loaded Windows runners
					// woke 1.6 s late elsewhere. Still under the 5 s watch timeout
					// (= watch_max_seconds), so a timeout cannot pass.
					if d := o.at.Sub(sent); d > 4*time.Second {
						t.Fatalf("watch on A woke %v after the send, want within 4 s", d)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("watch on A did not return")
				}
			})
		} else {
			send("hello") // sqlite has no wake leaf; leaf 4 still has its message
		}

		// (4) Delivery goes through the shared database: the cursor and the
		// acked mark live there, not in either process.
		t.Run("deliver-crosses-servers", func(t *testing.T) {
			got, err := patBusB.Receive(ctx, ab2bus.ReceiveInput{Session: session.ID})
			if err != nil {
				t.Fatalf("Receive through B: %v", err)
			}
			if len(got.Messages) != 1 || got.Messages[0].Content != "hello" || got.Batch == "" {
				t.Fatalf("Receive through B = %+v, want sam's one message and a batch token", got)
			}
			next, err := patBusB.Receive(ctx, ab2bus.ReceiveInput{Session: session.ID, Ack: got.Batch})
			if err != nil || next.AckIgnored || len(next.Messages) != 0 {
				t.Fatalf("ack through B = %+v, %v; want the ack honored and an empty batch", next, err)
			}
			again, err := patBusA.Receive(ctx, ab2bus.ReceiveInput{Session: session.ID})
			if err != nil || len(again.Messages) != 0 {
				t.Fatalf("Receive through A after the ack = %+v, %v; want an empty batch", again, err)
			}
		})

		// (5) A watch armed on B replaces the one armed on A (Gate 0 item 1,
		// Decision (Eric, 2026-10-21)); the control NOTIFY crosses servers.
		if e.Name == "postgres" {
			t.Run("watch-replaced-across-servers", func(t *testing.T) {
				out := make(chan watchOutcome, 1)
				go func() {
					res, err := patBusA.Watch(ctx, ab2bus.WatchInput{Session: session.ID, Timeout: 5 * time.Second})
					out <- watchOutcome{res, err, time.Now()}
				}()
				waitWatchRegistered(t, ctx, st, session.ID, firstWatch)
				time.Sleep(300 * time.Millisecond)
				armed := time.Now()
				go func() { _, _ = patBusB.Watch(ctx, ab2bus.WatchInput{Session: session.ID, Timeout: time.Second}) }()
				select {
				case o := <-out:
					codeOf(t, o.err, ab2bus.CodeReplaced)
					// 3 s, not 1.5: loaded Windows runners. A's watch runs to
					// its 5 s timeout unless the control NOTIFY arrives.
					if d := o.at.Sub(armed); d > 3*time.Second {
						t.Fatalf("A's watch was replaced %v after B armed, want within 3 s", d)
					}
				case <-time.After(12 * time.Second):
					t.Fatal("A's watch did not return")
				}
			})
		}

		stop()
	})
}

// replicaTick is one OnTick call of a replica.
type replicaTick struct {
	replica int
	ran     bool
	jobs    []string // every job the tick reported, run or skipped
	done    []string // the jobs that ran to completion without an error
}

// serveInstance is one cmd.Serve of TestReplicasMaintenanceExclusive.
type serveInstance struct {
	cancel context.CancelFunc
	errc   chan error
}

// TestReplicasMaintenanceExclusive: two Serve instances over one database,
// started together, and exactly one runs the maintenance jobs (Decisions 49
// and 68); when it stops, the other takes over. Blocks advisory-lock-ignored
// and sqlite-lease-ignored of scripts/check-gates-selftest.sh break it.
func TestReplicasMaintenanceExclusive(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		s1, reopen, dsn := openStoreDSN(t, e)
		s2, err := reopen()
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}

		cfg := core.Defaults()
		cfg.MaintenanceIntervalSeconds = 1
		probe, err := core.New(s1, cfg, core.Options{Now: time.Now})
		if err != nil {
			t.Fatal(err)
		}
		var jobNames []string
		for _, j := range maintenance.New(probe).Jobs() {
			jobNames = append(jobNames, j.Name)
		}

		var mu sync.Mutex
		var log []replicaTick
		onTick := func(n int) func(bool, []maintenance.JobResult) {
			return func(ran bool, rep []maintenance.JobResult) {
				tk := replicaTick{replica: n, ran: ran}
				for _, r := range rep {
					tk.jobs = append(tk.jobs, r.Name)
					if !r.Skipped && r.Err == nil {
						tk.done = append(tk.done, r.Name)
					}
				}
				mu.Lock()
				log = append(log, tk)
				mu.Unlock()
			}
		}

		start := make(chan struct{})
		run := func(n int, st ab2store.Store) serveInstance {
			ctx, cancel := context.WithCancel(context.Background())
			in := serveInstance{cancel: cancel, errc: make(chan error, 1)}
			c := cfg
			sc := cmd.Config{
				Listen: "127.0.0.1:0", Cfg: &c, Auth: server.RefuseAll{}, Registration: identities.ModeOpen,
				Store: st, Notifier: crossProcessNotifier(t, e, dsn), OnTick: onTick(n),
			}
			go func() { <-start; in.errc <- cmd.Serve(ctx, sc) }()
			return in
		}
		r1, r2 := run(1, s1), run(2, s2)
		defer r1.cancel()
		defer r2.cancel()
		close(start)

		// names[r] is every job a tick of replica r reported, whatever its
		// ran flag says (a non-holder must report none); done[r] the jobs
		// that ran without an error.
		snapshot := func() (ranBy, idle map[int]int, names, done map[int]map[string]bool) {
			mu.Lock()
			defer mu.Unlock()
			ranBy, idle = map[int]int{}, map[int]int{}
			names = map[int]map[string]bool{1: {}, 2: {}}
			done = map[int]map[string]bool{1: {}, 2: {}}
			for _, tk := range log {
				if tk.ran {
					ranBy[tk.replica]++
				} else {
					idle[tk.replica]++
				}
				for _, j := range tk.jobs {
					names[tk.replica][j] = true
				}
				for _, j := range tk.done {
					done[tk.replica][j] = true
				}
			}
			return
		}

		var holder, other int
		var holderRun, otherRun serveInstance
		t.Run("one-holder", func(t *testing.T) {
			time.Sleep(4 * time.Second)
			ranBy, idle, names, done := snapshot()
			switch {
			case ranBy[1] > 0 && ranBy[2] > 0:
				t.Fatalf("both replicas ran the jobs: ran %v idle %v", ranBy, idle)
			case ranBy[1] > 0:
				holder, other, holderRun, otherRun = 1, 2, r1, r2
			case ranBy[2] > 0:
				holder, other, holderRun, otherRun = 2, 1, r2, r1
			default:
				t.Fatalf("neither replica ran the jobs: idle %v", idle)
			}
			if ranBy[holder] < 2 {
				t.Errorf("holder %d ran %d ticks, want at least 2", holder, ranBy[holder])
			}
			for _, name := range jobNames {
				if !done[holder][name] {
					t.Errorf("job %q ran to completion in no tick of replica %d", name, holder)
				}
			}
			if len(names[other]) != 0 || idle[other] == 0 {
				t.Errorf("replica %d: want only idle ticks and at least one, got idle %d, jobs %v", other, idle[other], names[other])
			}
			var chans []ab2store.Channel
			if err := s1.Tx(context.Background(), func(ctx context.Context, tx ab2store.Tx) error {
				var err error
				chans, err = tx.ListChannels(ctx)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			general := 0
			for _, c := range chans {
				if c.Name == "general" {
					general++
				}
			}
			if general != 1 {
				t.Errorf("%d general channels after the simultaneous start, want 1", general)
			}
			// Losing the start race (EnsureGeneral, the listener) would end
			// a Serve early; both must still be serving.
			for n, in := range map[int]serveInstance{1: r1, 2: r2} {
				select {
				case err := <-in.errc:
					t.Fatalf("replica %d's Serve returned during the start: %v", n, err)
				default:
				}
			}
		})
		if holder == 0 {
			t.Fatal("no holder; failover cannot run")
		}

		t.Run("failover", func(t *testing.T) {
			holderRun.cancel()
			select {
			case err := <-holderRun.errc:
				if err != nil {
					t.Fatalf("holder's Serve after cancel: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("holder's Serve did not return")
			}
			ranByOther := func() int { r, _, _, _ := snapshot(); return r[other] }
			before := ranByOther()
			waitFor(t, 3*time.Second, fmt.Sprintf("replica %d to take over", other), func() bool { return ranByOther() > before })
			otherRun.cancel()
			select {
			case <-otherRun.errc:
			case <-time.After(10 * time.Second):
				t.Fatal("the other Serve did not return")
			}
		})
	})
}

// bearerKID is the kid in the header of a compact JWT.
func bearerKID(t *testing.T, raw string) string {
	t.Helper()
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		t.Fatalf("bearer has %d parts, want 3", len(parts))
	}
	hdr, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	var h struct {
		KID string `json:"kid"`
	}
	if err := json.Unmarshal(hdr, &h); err != nil {
		t.Fatal(err)
	}
	return h.KID
}

// TestReplicasTrust: two replicas over one database and forced renewals of the
// leaf (ADR 0019 sections 4.8 and 4.9). One fixture serves the whole test: it
// is installed once, its settings go to both replicas and to the host commands.
// A forced renewal always revokes (Ruling 6) every unexpired leaf of the
// configured key but the new one, the other replica's included, so each API
// caller exchanges again afterwards and the other replica issues a leaf of its
// own. The leaves are counted by scripts/m7-exit-checks.sh (3 on SQLite, 4 on
// Postgres, where a watch can wake across the servers).
func TestReplicasTrust(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rst, reopen, dsn := openStoreDSN(t, e)
		fix := serverTrust(t, rst)
		trust := fix.Sets()
		a := startReplica(t, ctx, "A", e, dsn, trust...)
		b := startReplica(t, ctx, "B", e, dsn, trust...)
		stopped := false
		stop := func() {
			if stopped {
				return
			}
			stopped = true
			cancel()
			for _, r := range []*replica{a, b} {
				select {
				case code := <-r.done:
					if code != 0 {
						t.Errorf("replica %s: Run returned %d after cancel, want 0; stderr %q", r.name, code, r.stderr.String())
					}
				case <-time.After(5 * time.Second):
					t.Errorf("replica %s: Run did not return within 5 s of cancel", r.name)
				}
			}
		}
		defer stop()

		storeFlag := "-sqlite"
		if e.Name == "postgres" {
			storeFlag = "-postgres"
		}
		admin := func(args ...string) (int, string, string) {
			var so, se bytes.Buffer
			code := cmd.RunAdmin(ctx, append([]string{storeFlag, dsn}, args...), nil, &so, &se)
			return code, so.String(), se.String()
		}
		// loginEventually exchanges an assertion of w through r, retrying while the
		// replica has no usable leaf (a revocation took it; its renewal loop
		// issues the next one).
		loginEventually := func(r *replica, w *replicaWho) (string, *remote.Bus) {
			t.Helper()
			deadline := time.Now().Add(30 * time.Second)
			for {
				at, err := remote.Token(ctx, r.client, w.assertionFor(t))
				if err == nil {
					return at.Token, remote.New(r.clientWith(t, at.Token))
				}
				if time.Now().After(deadline) {
					t.Fatalf("token for %s through %s: %v", w.name, r.name, err)
				}
				time.Sleep(200 * time.Millisecond)
			}
		}

		root := newReplicaWho(t, "root")
		a.register(t, ctx, root)
		if code, so, se := admin(append(trust, "admins", "add", "-identity", "root")...); code != 0 {
			t.Fatalf("admins add: %d %s%s", code, so, se)
		}
		// The forced renewal needs the human claim (ADR 0019 Decision 28), and
		// the token endpoint here has no provider: a human bearer for root is
		// signed by a leaf another replica issued (a row in the Store), which
		// either replica accepts once a listing made it reload. Every renewal
		// revokes it, so each call takes a fresh one.
		leafCore, err := core.New(rst, core.Defaults(), core.Options{})
		if err != nil {
			t.Fatal(err)
		}
		humanRoot := func(r *replica) *remote.Bus {
			t.Helper()
			priv, leaf := fix.Leaf(t, leafCore, time.Now(), 24*time.Hour)
			_, agentBus := loginEventually(r, root)
			if _, err := agentBus.ListSigningKeys(ctx); err != nil { // the reload that makes the new leaf known
				t.Fatalf("ListSigningKeys through %s: %v", r.name, err)
			}
			raw := trusttest.LeafBearerAs(t, priv, leaf, replicaIssuer, "root", token.KindHuman, "root@corp.example", time.Now(), time.Hour)
			return remote.New(r.clientWith(t, raw))
		}

		// (1) A bearer minted through one replica is accepted by the other, in
		// both directions: each replica reads the leaves the other stored.
		t.Run("bearer-crosses-replicas", func(t *testing.T) {
			bearerA, _ := a.login(t, ctx, root)
			if status, body := getChannels(t, b.base, bearerA); status != http.StatusOK {
				t.Fatalf("GET /v1/channels through B with A's bearer = %d %s, want 200", status, body)
			}
			bearerB, _ := b.login(t, ctx, root)
			if status, body := getChannels(t, a.base, bearerB); status != http.StatusOK {
				t.Fatalf("GET /v1/channels through A with B's bearer = %d %s, want 200", status, body)
			}
		})

		// (2) A forced renewal through A (it revokes every other leaf, so the one
		// that signed the caller's bearer too): A mints with the new leaf after an
		// exchange, B (which has never seen it) accepts that bearer at once
		// through the unknown-key reload, and having reloaded refuses the bearer
		// of the leaf the renewal revoked and issues a new leaf of its own. A
		// second renewal makes A refuse the first one's bearer at once and B
		// within one reload interval.
		t.Run("forced-renewal-revokes-across", func(t *testing.T) {
			bearerOld, rootBusA := loginEventually(a, root)
			_, err := rootBusA.RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{})
			codeOf(t, err, ab2bus.CodeForbidden) // root's agent bearer
			rot, err := humanRoot(a).RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{})
			if err != nil {
				t.Fatalf("RotateSigningKey through A: %v", err)
			}
			if status, body := getChannels(t, a.base, bearerOld); status != http.StatusUnauthorized {
				t.Fatalf("A with the old leaf's bearer = %d %s, want 401", status, body)
			}
			bearer2, _ := a.login(t, ctx, root)
			if got := bearerKID(t, bearer2); got != rot.Current.Thumbprint {
				t.Fatalf("A minted with kid %s, want the new current %s", got, rot.Current.Thumbprint)
			}
			if status, body := getChannels(t, a.base, bearer2); status != http.StatusOK {
				t.Fatalf("GET /v1/channels through A = %d %s, want 200", status, body)
			}
			if status, body := getChannels(t, b.base, bearer2); status != http.StatusOK {
				t.Fatalf("GET /v1/channels through B with the new leaf's bearer = %d %s, want 200 (unknown-key reload)", status, body)
			}

			// B, having reloaded, refuses a bearer of a leaf A's renewal revoked and
			// has issued a new leaf of its own: its key list names a current leaf
			// that is not the one it started with and not A's.
			deadline := time.Now().Add(token.ReloadInterval + 20*time.Second)
			for {
				set, err := remote.New(b.clientWith(t, bearer2)).ListSigningKeys(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if len(set.Keys) > 0 && set.Keys[0].State == ab2bus.SigningKeyCurrent &&
					set.Keys[0].Thumbprint != b.leaf && set.Keys[0].Thumbprint != rot.Current.Thumbprint {
					if status, body := getChannels(t, b.base, bearerOld); status != http.StatusUnauthorized {
						t.Fatalf("B with A's old leaf's bearer = %d %s, want 401", status, body)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("B has no new current leaf of its own after %s: %+v", token.ReloadInterval+20*time.Second, set)
				}
				time.Sleep(500 * time.Millisecond)
			}

			// open note: signing-keys 9
			if _, err := humanRoot(a).RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{}); err != nil {
				t.Fatalf("second rotation through A: %v", err)
			}
			if status, body := getChannels(t, a.base, bearer2); status != http.StatusUnauthorized {
				t.Fatalf("A with the revoked leaf's bearer = %d %s, want 401 at once", status, body)
			}
			deadline = time.Now().Add(token.ReloadInterval + 5*time.Second)
			for {
				status, body := getChannels(t, b.base, bearer2)
				if status == http.StatusUnauthorized {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("B still accepts the revoked leaf's bearer after %s: %d %s", token.ReloadInterval+5*time.Second, status, body)
				}
				time.Sleep(500 * time.Millisecond)
			}
		})

		// (3) Two changes at once. First two host rotations (section 4.8): the
		// trust lock admits one at a time, so each exits 0 or, meeting the lock, 1
		// saying to try again; at least one wins, and afterwards every leaf that
		// was there before the race is revoked. Then two forced renewals at once,
		// one through each replica: each ends as a success or as a retryable
		// unavailable (never an error that is not retryable); a round in which
		// one of them met the lock is awaited (a renewal that starts after the
		// other's end meets no lock, so a round can pass with two successes); the
		// loser, retried with a fresh bearer, succeeds.
		t.Run("two-forced-renewals", func(t *testing.T) {
			st, err := reopen()
			if err != nil {
				t.Fatal(err)
			}
			hc, err := core.New(st, core.Defaults(), core.Options{})
			if err != nil {
				t.Fatal(err)
			}
			var before []string
			for range 3 {
				_, leaf := fix.Leaf(t, hc, time.Now(), 24*time.Hour)
				before = append(before, pki.Thumbprint(leaf.Raw))
			}
			var codes [2]int
			var errs [2]string
			var wg sync.WaitGroup
			for i := range codes {
				wg.Add(1)
				go func() {
					defer wg.Done()
					codes[i], _, errs[i] = admin(append(trust, "signing-key", "rotate")...)
				}()
			}
			wg.Wait()
			zero := 0
			for i, c := range codes {
				switch c {
				case 0:
					zero++
				case 1:
					if !strings.Contains(errs[i], "try again") {
						t.Errorf("the losing rotation's stderr = %q, want the retry text", errs[i])
					}
				default:
					t.Errorf("rotation %d: exit %d, stderr %q", i, c, errs[i])
				}
			}
			if zero == 0 {
				t.Fatalf("exit codes %v (stderr %q, %q), want at least one 0", codes, errs[0], errs[1])
			}
			code, out, se := admin(append(trust, "signing-key", "list")...)
			if code != 0 {
				t.Fatalf("list: %d %s", code, se)
			}
			lines := strings.Split(out, "\n")
			for _, tp := range append(before, a.leaf, b.leaf) {
				found := false
				for _, l := range lines {
					if strings.Contains(l, tp) {
						found = true
						if !strings.HasSuffix(l, " revoked") {
							t.Errorf("the leaf %s is not revoked after the race: %q", tp, l)
						}
					}
				}
				if !found {
					t.Errorf("list after the race lacks the leaf %s:\n%s", tp, out)
				}
			}

			met := false
			for round := 0; round < 8 && !met; round++ {
				loginEventually(a, root)
				loginEventually(b, root)
				busA, busB := humanRoot(a), humanRoot(b)
				var errs [2]error
				var wg sync.WaitGroup
				start := make(chan struct{})
				for i, bus := range []*remote.Bus{busA, busB} {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						_, errs[i] = bus.RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{})
					}()
				}
				close(start)
				wg.Wait()
				won, lost := 0, -1
				for i, err := range errs {
					if err == nil {
						won++
						continue
					}
					var be *ab2bus.Error
					if !errors.As(err, &be) || be.Code != ab2bus.CodeUnavailable || !be.Retryable {
						t.Fatalf("renewal %d: %v, want success or a retryable unavailable", i, err)
					}
					lost = i
				}
				if won == 0 {
					t.Fatalf("no renewal won: %v", errs)
				}
				if lost < 0 {
					continue
				}
				met = true
				r := []*replica{a, b}[lost]
				loginEventually(r, root)
				if _, err := humanRoot(r).RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{}); err != nil {
					t.Fatalf("the retry of the renewal that met the lock: %v", err)
				}
			}
			if !met {
				t.Fatal("in 8 rounds of two renewals at once, none met the trust lock")
			}
		})

		// (4) A watch armed on B with the number it holds wakes (count 0, a
		// different number) within 5 seconds of a forced renewal through A: the
		// doorbell crossed the servers. Postgres only, as the cross-server leaves
		// of TestReplicasWake: two servers over one SQLite file share no hints.
		if e.Name == "postgres" {
			t.Run("watch-wakes-across-replicas", func(t *testing.T) {
				_, busB := loginEventually(b, root)
				busA := humanRoot(a)
				sess, err := busB.Open(ctx, ab2bus.OpenSessionInput{})
				if err != nil {
					t.Fatalf("Open through B: %v", err)
				}
				defer func() { _ = busB.Close(context.Background(), ab2bus.CloseSessionInput{Session: sess.ID}) }()
				if sess.TrustNumber == nil {
					t.Fatal("the session of B carries no trust number")
				}
				num := *sess.TrustNumber
				out := make(chan watchOutcome, 1)
				go func() {
					res, err := busB.Watch(ctx, ab2bus.WatchInput{Session: sess.ID, Timeout: 5 * time.Second, TrustNumber: &num})
					out <- watchOutcome{res, err, time.Now()}
				}()
				waitWatchRegistered(t, ctx, rst, sess.ID, "")
				time.Sleep(300 * time.Millisecond)
				renewed := time.Now()
				if _, err := busA.RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{}); err != nil {
					t.Fatalf("RotateSigningKey through A: %v", err)
				}
				select {
				case o := <-out:
					if o.err != nil {
						t.Fatalf("watch on B: %v", o.err)
					}
					if !o.res.Woke || o.res.Count != 0 || o.res.TrustNumber == nil || *o.res.TrustNumber == num {
						t.Fatalf("watch on B = %+v (held number %d), want woke, count 0 and another number", o.res, num)
					}
					if d := o.at.Sub(renewed); d > 5*time.Second {
						t.Fatalf("watch on B woke %v after the renewal, want within 5 s", d)
					}
				case <-time.After(12 * time.Second):
					t.Fatal("watch on B did not return")
				}
			})
		}
		stop()
	})
}

// discoverBundle is the trust bundle r's discover answer carries, as the
// client's trust store takes it.
func (r *replica) discoverBundle(t *testing.T, ctx context.Context) trust.Bundle {
	t.Helper()
	resp, err := r.client.DiscoverWithResponse(ctx)
	if err != nil || resp.JSON200 == nil || resp.JSON200.Trust == nil {
		t.Fatalf("discover through %s = %+v, %v; want trust material", r.name, resp, err)
	}
	b := remote.FromGenTrustBundle(*resp.JSON200.Trust)
	return trust.Bundle{
		TrustNumber: b.TrustNumber, Intermediates: b.Intermediates, RootCRL: b.RootCRL,
		LeafCRLs: b.LeafCRLs, Root: b.Root, Installation: b.Installation,
	}
}

// layered pins a fresh trust directory from r's discover answer and puts the
// client trust layer (no session rules) over inner.
func (r *replica) layered(t *testing.T, ctx context.Context, inner ab2bus.Bus, identity string) ab2bus.Bus {
	t.Helper()
	st := trust.Store{Dir: filepath.Join(t.TempDir(), "trust", "replicas")}
	exp := trust.Expect{Server: r.base}
	b := r.discoverBundle(t, ctx)
	if _, err := st.Accept(b, exp, false); err != nil {
		t.Fatalf("trust Accept: %v", err)
	}
	if _, err := st.Apply(b); err != nil {
		t.Fatalf("trust Apply: %v", err)
	}
	return client.NewLayer(inner, client.LayerOptions{
		Store: st, DataDir: t.TempDir(), Profile: "replicas", Identity: identity, Expect: exp,
		Discover: func(ctx context.Context) (trust.Bundle, error) { return r.discoverBundle(t, ctx), nil },
	})
}

// TestReplicasHumanMessages (ADR 0019 spec 2 section 8): two replicas over one
// database, each with its own leaf. A human message signed through A verifies
// when read through B, and a forced renewal on A moves B to a new leaf: what
// the revoked leaves signed is dropped, what B signs afterwards verifies. The
// two leaves are counted by scripts/m7-exit-checks.sh (2 per engine).
func TestReplicasHumanMessages(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rst, _, dsn := openStoreDSN(t, e)
		fix := serverTrust(t, rst)
		sets := fix.Sets()
		a := startReplica(t, ctx, "A", e, dsn, sets...)
		b := startReplica(t, ctx, "B", e, dsn, sets...)
		stopped := false
		stop := func() {
			if stopped {
				return
			}
			stopped = true
			cancel()
			for _, r := range []*replica{a, b} {
				select {
				case code := <-r.done:
					if code != 0 {
						t.Errorf("replica %s: Run returned %d after cancel, want 0; stderr %q", r.name, code, r.stderr.String())
					}
				case <-time.After(5 * time.Second):
					t.Errorf("replica %s: Run did not return within 5 s of cancel", r.name)
				}
			}
		}
		defer stop()
		storeFlag := "-sqlite"
		if e.Name == "postgres" {
			storeFlag = "-postgres"
		}
		loginEventually := func(r *replica, w *replicaWho) (string, *remote.Bus) {
			t.Helper()
			deadline := time.Now().Add(30 * time.Second)
			for {
				at, err := remote.Token(ctx, r.client, w.assertionFor(t))
				if err == nil {
					return at.Token, remote.New(r.clientWith(t, at.Token))
				}
				if time.Now().After(deadline) {
					t.Fatalf("token for %s through %s: %v", w.name, r.name, err)
				}
				time.Sleep(200 * time.Millisecond)
			}
		}

		root := newReplicaWho(t, "root")
		a.register(t, ctx, root)
		var so, se bytes.Buffer
		if code := cmd.RunAdmin(ctx, append([]string{storeFlag, dsn}, append(sets, "admins", "add", "-identity", "root")...), nil, &so, &se); code != 0 {
			t.Fatalf("admins add: %d %s%s", code, so.String(), se.String())
		}
		now := time.Now().UnixMilli()
		everyone := []ab2store.ACLEntry{{Identity: "everyone", Permissions: []ab2store.Permission{ab2store.PermRead, ab2store.PermWrite, ab2store.PermAdmin}}}
		if err := rst.Tx(ctx, func(ctx context.Context, tx ab2store.Tx) error {
			for _, who := range []string{"dana@corp.example", "root@corp.example"} {
				if err := tx.CreateHuman(ctx, ab2store.HumanBinding{Identity: who, ClaimType: ab2store.ClaimEmail, Value: who}, now); err != nil {
					return err
				}
			}
			seq, err := tx.MaxSeq(ctx)
			if err != nil {
				return err
			}
			_, err = tx.CreateChannel(ctx, ab2store.ChannelCreate{Name: "dev", Kind: ab2store.KindOrdinary, Creator: "root", ACL: everyone, CreatedSeq: seq, CreatedAt: now})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		leafCore, err := core.New(rst, core.Defaults(), core.Options{})
		if err != nil {
			t.Fatal(err)
		}
		// humanBus is a Bus on r for a human bearer signed by a leaf another
		// replica issued (as TestReplicasTrust's humanRoot): a listing makes r
		// reload and know it. Every renewal revokes it, so each use takes a fresh one.
		humanBus := func(r *replica, identity, email string) *remote.Bus {
			t.Helper()
			priv, leaf := fix.Leaf(t, leafCore, time.Now(), 24*time.Hour)
			_, agentBus := loginEventually(r, root)
			if _, err := agentBus.ListSigningKeys(ctx); err != nil {
				t.Fatalf("ListSigningKeys through %s: %v", r.name, err)
			}
			raw := trusttest.LeafBearerAs(t, priv, leaf, replicaIssuer, identity, token.KindHuman, email, time.Now(), time.Hour)
			return remote.New(r.clientWith(t, raw))
		}
		leafOf := func(seq int64) int64 {
			t.Helper()
			var m ab2store.Message
			if err := rst.Read(ctx, func(ctx context.Context, tx ab2store.Tx) (err error) { m, err = tx.Message(ctx, seq); return }); err != nil {
				t.Fatal(err)
			}
			if m.LeafID == nil {
				t.Fatalf("seq %d has no leaf id", seq)
			}
			return *m.LeafID
		}
		var firstSeq int64

		t.Run("signed-by-a-verifies-through-b", func(t *testing.T) {
			res, err := humanBus(a, "dana@corp.example", "dana@corp.example").Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "signed through A"})
			if err != nil {
				t.Fatalf("Send through A: %v", err)
			}
			firstSeq = res.Seq
			_, rootB := loginEventually(b, root)
			reader := b.layered(t, ctx, rootB, "root")
			got, err := reader.History(ctx, ab2bus.HistoryInput{Channel: "dev"})
			if err != nil || len(got) != 1 {
				t.Fatalf("History through B = %+v, %v; want one message", got, err)
			}
			m := got[0]
			if m.Dropped != "" || m.Content != "signed through A" || m.Sender != "dana@corp.example" ||
				m.Origin == nil || *m.Origin != (ab2bus.Origin{Source: "api", Email: "dana@corp.example"}) {
				t.Fatalf("the message read through B = %+v, want it verified with origin api", m)
			}
		})

		t.Run("forced-renewal-on-a-moves-b-to-a-new-leaf", func(t *testing.T) {
			oldLeaf := leafOf(firstSeq)
			// root is the administrator; a forced renewal also needs the request's
			// human claim (ADR 0019 Decision 28), which humanBus adds to root's
			// bearer. An agent bearer for root would be forbidden.
			rot, err := humanBus(a, "root", "root@corp.example").RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{})
			if err != nil {
				t.Fatalf("RotateSigningKey through A: %v", err)
			}
			var signedBefore int64
			for _, r := range rot.Revoked {
				signedBefore += r.HumanMessages
			}
			if signedBefore != 1 {
				t.Errorf("rotation revoked %+v, want one human message in all", rot.Revoked)
			}
			// B reloads within a reload interval; its discover answer carries
			// the renewal's CRL from then on.
			deadline := time.Now().Add(token.ReloadInterval + 20*time.Second)
			for b.discoverBundle(t, ctx).TrustNumber < rot.TrustNumber {
				if time.Now().After(deadline) {
					t.Fatalf("B's trust number is still below %d after %s", rot.TrustNumber, token.ReloadInterval+20*time.Second)
				}
				time.Sleep(500 * time.Millisecond)
			}
			// The layers are built after the renewal, so they hold its CRLs.
			_, rootB := loginEventually(b, root)
			readerB := b.layered(t, ctx, rootB, "root")
			got, err := readerB.History(ctx, ab2bus.HistoryInput{Channel: "dev"})
			if err != nil || len(got) != 1 || got[0].Dropped != string(provenance.Revoked) {
				t.Fatalf("History through B after the renewal = %+v, %v; want the message dropped as revoked", got, err)
			}

			// B moves to a leaf of its own: a human send through B succeeds once
			// its loop issued one, under a leaf that is not the old one, and verifies.
			var seq int64
			deadline = time.Now().Add(30 * time.Second)
			for {
				res, err := humanBus(b, "dana@corp.example", "dana@corp.example").Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "signed through B after the renewal"})
				if err == nil {
					seq = res.Seq
					break
				}
				if ab2bus.CodeOf(err) != ab2bus.CodeUnavailable || time.Now().After(deadline) {
					t.Fatalf("Send through B after the renewal: %v", err)
				}
				time.Sleep(300 * time.Millisecond)
			}
			if newLeaf := leafOf(seq); newLeaf == oldLeaf {
				t.Errorf("the new message is under the old leaf row %d", oldLeaf)
			}
			_, rootA := loginEventually(a, root)
			readerA := a.layered(t, ctx, rootA, "root")
			got, err = readerA.History(ctx, ab2bus.HistoryInput{Channel: "dev"})
			if err != nil || len(got) != 2 {
				t.Fatalf("History through A = %+v, %v; want two entries", got, err)
			}
			by := map[int64]ab2bus.Message{}
			for _, m := range got {
				by[m.Seq] = m
			}
			if by[firstSeq].Dropped != string(provenance.Revoked) || by[seq].Dropped != "" || by[seq].Content != "signed through B after the renewal" {
				t.Errorf("through A: old %+v, new %+v; want the old revoked and the new verified", by[firstSeq], by[seq])
			}
		})
	})
}

// TestReplicasInspection is the issue #5 replica check: two `agentmesh server`
// replicas set from inspection_endpoint each call the one inspector for their
// own writes; a refusal is a 422 inspection_rejected and stores nothing; a
// failing inspector makes a send retryable unavailable and health degraded. It
// has no t.Run leaf, so the counted Milestone 7 leaves do not change.
func TestReplicasInspection(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ist, _, dsn := openStoreDSN(t, e)

		var requests, failing atomic.Int64
		insp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if failing.Load() != 0 {
				http.Error(w, "down", http.StatusInternalServerError)
				return
			}
			var req struct {
				Record struct {
					Content string `json:"content"`
				} `json:"record"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if req.Record.Content == "no" {
				_, _ = w.Write([]byte(`{"verdict":"refuse","code":"blocked","reason":"not allowed"}`))
				return
			}
			_, _ = w.Write([]byte(`{"verdict":"allow"}`))
		}))
		defer insp.Close()

		set := append([]string{"-set", "inspection_endpoint=" + insp.URL}, serverTrust(t, ist).Sets()...)
		a := startReplica(t, ctx, "A", e, dsn, set...)
		b := startReplica(t, ctx, "B", e, dsn, set...)
		defer func() {
			cancel()
			for _, r := range []*replica{a, b} {
				select {
				case <-r.done:
				case <-time.After(5 * time.Second):
					t.Errorf("replica %s: Run did not return within 5 s of cancel", r.name)
				}
			}
		}()

		pat := newReplicaWho(t, "pat")
		a.register(t, ctx, pat)
		bearer, busA := a.login(t, ctx, pat)
		clientB := b.clientWith(t, bearer)
		busB := remote.New(clientB)
		if _, err := busA.CreateChannel(ctx, ab2bus.CreateChannelInput{Name: "dev"}); err != nil {
			t.Fatalf("CreateChannel: %v", err)
		}
		count := func() int {
			t.Helper()
			msgs, err := busA.History(ctx, ab2bus.HistoryInput{Channel: "dev", Count: 50})
			if err != nil {
				t.Fatalf("History: %v", err)
			}
			return len(msgs)
		}

		// Each replica calls the inspector once for its own send.
		for _, s := range []struct {
			who string
			bus *remote.Bus
		}{{"A", busA}, {"B", busB}} {
			if _, err := s.bus.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "yes"}); err != nil {
				t.Fatalf("Send through %s: %v", s.who, err)
			}
		}
		if n := requests.Load(); n != 2 {
			t.Fatalf("inspector saw %d requests for two sends, want 2", n)
		}
		if n := count(); n != 2 {
			t.Fatalf("%d messages after two allowed sends, want 2", n)
		}

		// A refusal through the second replica: inspection_rejected, 422, stored nothing.
		_, err := busB.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "no"})
		codeOf(t, err, ab2bus.CodeInspectionRejected)
		var be *ab2bus.Error
		if !errors.As(err, &be) || be.Retryable || !strings.Contains(be.Message, "rejected by inspection (blocked): not allowed") {
			t.Fatalf("refusal = %v", err)
		}
		resp, err := clientB.SendMessageWithResponse(ctx, "dev", &gen.SendMessageParams{}, gen.SendRequest{Content: "no"})
		if err != nil {
			t.Fatalf("raw send: %v", err)
		}
		if resp.StatusCode() != http.StatusUnprocessableEntity {
			t.Fatalf("raw refused send status %d, want 422; body %s", resp.StatusCode(), resp.Body)
		}
		if n := requests.Load(); n != 4 {
			t.Fatalf("inspector saw %d requests, want 4", n)
		}
		if n := count(); n != 2 {
			t.Fatalf("%d messages after refusals, want 2", n)
		}
		if h, err := busA.Health(ctx); err != nil || h.Status != ab2bus.HealthOK {
			t.Fatalf("health before the inspector fails = %+v, %v, want ok", h, err)
		}

		// A failing inspector closes writes (retryable) and degrades health.
		failing.Store(1)
		_, err = busA.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "yes"})
		codeOf(t, err, ab2bus.CodeUnavailable)
		if !errors.As(err, &be) || !be.Retryable {
			t.Fatalf("failed inspection = %v, want retryable", err)
		}
		if n := count(); n != 2 {
			t.Fatalf("%d messages after a failed inspection, want 2", n)
		}
		for _, bus := range []*remote.Bus{busA, busB} {
			if h, err := bus.Health(ctx); err != nil || h.Status != ab2bus.HealthDegraded || h.Tier != ab2bus.TierIdentity {
				t.Fatalf("health with a failing inspector = %+v, %v, want degraded at the identity tier", h, err)
			}
		}
	})
}
