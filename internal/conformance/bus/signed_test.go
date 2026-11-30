package bus

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/auth/token"
	ab2bus "github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/dbtest"
	"github.com/ericfitz/agentmesh/internal/provenance"
	ab2store "github.com/ericfitz/agentmesh/internal/store"
)

var everyoneRWA = []ab2store.ACLEntry{{Identity: "everyone", Permissions: []ab2store.Permission{ab2store.PermRead, ab2store.PermWrite, ab2store.PermAdmin}}}

// checkEveryRow fails unless every stored row of kind human has a blob that
// verifies and a leaf id of an existing leaf row, and every other row has
// neither. It returns the number of human rows.
func (h *harness) checkEveryRow() (humans int) {
	h.t.Helper()
	var max int64
	h.tx(func(ctx context.Context, tx ab2store.Tx) (err error) { max, err = tx.MaxSeq(ctx); return })
	for seq := int64(1); seq <= max; seq++ {
		var m ab2store.Message
		var err error
		h.tx(func(ctx context.Context, tx ab2store.Tx) error {
			m, err = tx.Message(ctx, seq)
			if errors.Is(err, ab2store.ErrNotFound) {
				err = nil
				m = ab2store.Message{}
			}
			return err
		})
		if err != nil {
			h.t.Fatal(err)
		}
		switch {
		case m.Seq == 0:
		case m.SenderKind == ab2store.IdentityHuman:
			humans++
			h.verifyRow(m)
		case m.Signed != "" || m.LeafID != nil:
			h.t.Errorf("seq %d (%s, sender %q, type %q) is not human but has signed %q leaf %v", seq, m.SenderKind, m.Sender, m.Type, m.Signed, m.LeafID)
		}
	}
	return humans
}

// TestSignedCoverage: every write path signs exactly the human rows
// (section 4.2): a human's send, memory edit, task create, an update that
// re-ranks two siblings, claim and release; an agent's send, memory edit and
// task update. The reclaim is covered by TestReclaimUnderHumanCallerIsAgent
// and the bridge's not-invited text by TestBridgeNoticeUnsigned: both stay
// unsigned.
func TestSignedCoverage(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		x := newSlackFixOpts(t, e, harnessOptions{signing: true}, nil)
		h := x.h
		bearer := h.bearerBuses()
		h.channel("dev", ab2store.KindOrdinary, "pat", everyoneRWA)
		h.channel("notes", ab2store.KindMemory, "pat", everyoneRWA)
		todo := h.channel("todo", ab2store.KindTasks, "pat", everyoneRWA)
		h.session("pat", "pat")
		h.session(slAlice, "alice")
		h.ensureIdentity("pat")
		human := bearer(slAlice, token.KindHuman, slAlice)
		agent := bearer("pat", token.KindAgent, "")

		// Messages.
		for _, b := range []ab2bus.Bus{human, agent} {
			if _, err := b.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "hello"}); err != nil {
				t.Fatalf("Send: %v", err)
			}
		}
		// Memories: each kind creates one, then edits it.
		for _, b := range []ab2bus.Bus{human, agent} {
			res, err := b.Send(ctx, ab2bus.SendInput{Channel: "notes", Content: "fact"})
			if err != nil || res.MemoryID == nil {
				t.Fatalf("Send to memory = %+v, %v", res, err)
			}
			if _, err := b.Edit(ctx, ab2bus.EditMemoryInput{ID: *res.MemoryID, Content: taskPtr("fact, edited")}); err != nil {
				t.Fatalf("Edit: %v", err)
			}
		}
		// Tasks: create, claim and release as a human; an agent's update; a
		// re-rank of corrupt siblings caused by a human and by an agent.
		made, err := human.Create(ctx, ab2bus.TaskCreateInput{Channel: "todo", Subject: "one"})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := human.Claim(ctx, ab2bus.TaskClaimInput{ID: made.ID, LeasedUntil: h.taskLeaseIn(time.Hour)}); err != nil {
			t.Fatalf("Claim: %v", err)
		}
		if _, err := human.Release(ctx, ab2bus.TaskReleaseInput{ID: made.ID}); err != nil {
			t.Fatalf("Release: %v", err)
		}
		if _, err := agent.Update(ctx, ab2bus.TaskPatch{ID: made.ID, Description: taskPtr("by the agent")}); err != nil {
			t.Fatalf("agent Update: %v", err)
		}
		for i, b := range []ab2bus.Bus{human, agent} {
			a := rawTask(h, todo, "a", "V")
			rawTask(h, todo, "b", "V") // equal ranks: the next write re-ranks
			if _, err := b.Create(ctx, ab2bus.TaskCreateInput{Channel: "todo", Subject: "c", After: a}); err != nil {
				t.Fatalf("Create across a collision (%d): %v", i, err)
			}
		}
		// Two siblings that collide again, moved by a human update.
		rawTask(h, todo, "a2", "Z")
		b2 := rawTask(h, todo, "b2", "Z")
		if _, err := human.Update(ctx, ab2bus.TaskPatch{ID: made.ID, Before: b2}); err != nil {
			t.Fatalf("Update across a collision: %v", err)
		}

		// The bridge's not-invited text is an agent row.
		x.slChannel("job1-chat", "job1", nil)
		if _, err := x.create("job1-chat", ""); err != nil {
			t.Fatalf("bridge create: %v", err)
		}

		if n := h.checkEveryRow(); n < 8 {
			t.Errorf("only %d human rows: a path did not write one", n)
		}
	})
}

// TestReclaimUnderHumanCallerIsAgent (Review Focus 1): a system write made
// inside a human's request stays an unsigned agent row. A human's task list
// read reclaims an abandoned task; the revision names no sender.
func TestReclaimUnderHumanCallerIsAgent(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		h := newHarness(t, e, harnessOptions{signing: true})
		bearer := h.bearerBuses()
		h.channel("work", ab2store.KindTasks, "pat", everyoneRWA)
		h.session("pat", "pat")
		h.human("eric@corp.example")
		agent := bearer("pat", token.KindAgent, "")
		human := bearer("eric@corp.example", token.KindHuman, "eric@corp.example")

		made, err := agent.Create(ctx, ab2bus.TaskCreateInput{Channel: "work", Subject: "first"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := agent.Claim(ctx, ab2bus.TaskClaimInput{ID: made.ID, LeasedUntil: h.taskLeaseIn(10 * time.Second)}); err != nil {
			t.Fatal(err)
		}
		h.clock.Advance(11 * time.Second)
		got, err := human.List(ctx, ab2bus.TaskListInput{Channel: "work"})
		if err != nil || len(got) != 1 || got[0].Status != "pending" {
			t.Fatalf("List = %+v, %v; want the task reclaimed to pending", got, err)
		}
		var reclaimed *ab2store.Message
		for _, r := range h.taskRevisions(made.ID) {
			if r.Type == "reclaimed" {
				reclaimed = &r
			}
		}
		if reclaimed == nil {
			t.Fatal("no reclaimed revision")
		}
		if reclaimed.SenderKind != ab2store.IdentityAgent || reclaimed.Sender != "" || reclaimed.Signed != "" || reclaimed.LeafID != nil {
			t.Errorf("reclaim row: kind %q sender %q signed %q leaf %v; want an unsigned agent row with no sender", reclaimed.SenderKind, reclaimed.Sender, reclaimed.Signed, reclaimed.LeafID)
		}
		h.checkEveryRow()
	})
}

// TestBothConfigurationsDeliverHumans: the same assertions on a human's
// message under both configurations. The local run stores a human row with no
// blob and delivers no origin; the inproc run signs it and the layer delivers
// it verified with origin api and the bearer's email (section 7).
func TestBothConfigurationsDeliverHumans(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		h := newHarness(t, e, harnessOptions{})
		h.channel("dev", ab2store.KindOrdinary, "pat", everyoneRWA)
		human := h.human("eric@corp.example")
		agent := h.as("pat")
		res, err := human.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "from a human"})
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
		row := h.rowOf(res.Seq)
		got, err := agent.History(ctx, ab2bus.HistoryInput{Channel: "dev"})
		if err != nil || len(got) != 1 {
			t.Fatalf("History = %+v, %v; want one message", got, err)
		}
		m := got[0]
		if m.Content != "from a human" || m.Sender != "eric@corp.example" || m.SenderKind != ab2bus.IdentityHuman || m.Dropped != "" || m.Signed != "" || m.Certificate != "" {
			t.Fatalf("delivered %+v", m)
		}
		switch transport {
		case "local":
			if m.Origin != nil || row.Signed != "" || row.LeafID != nil {
				t.Errorf("local: origin %+v, row signed %q leaf %v; want none", m.Origin, row.Signed, row.LeafID)
			}
		default:
			if m.Origin == nil || *m.Origin != (ab2bus.Origin{Source: "api", Email: "eric@corp.example"}) {
				t.Errorf("inproc: origin %+v, want api and the email", m.Origin)
			}
			if p := h.verifyRow(row); p.Content != "from a human" {
				t.Errorf("inproc: payload %+v", p)
			}
		}
	})
}

// TestTamperedRowIsDropped (section 5 item 1): over a stored human row changed
// by hand, the layer reads from the payload and never the plain columns.
func TestTamperedRowIsDropped(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		h := newHarness(t, e, harnessOptions{signing: true})
		bearer := h.bearerBuses()
		h.channel("dev", ab2store.KindOrdinary, "pat", everyoneRWA)
		h.human("eric@corp.example")
		h.ensureIdentity("pat")
		human := bearer("eric@corp.example", token.KindHuman, "eric@corp.example")
		var seq [5]int64
		for i := range seq {
			res, err := human.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "original " + string(rune('a'+i))})
			if err != nil {
				t.Fatalf("Send %d: %v", i, err)
			}
			seq[i] = res.Seq
		}
		h.rawExec("UPDATE messages SET content = ? WHERE seq = ?", "tampered plain copy", seq[1])
		bad := h.rowOf(seq[2]).Signed
		bad = bad[:strings.LastIndex(bad, ".")+1] + "AAAA" + bad[strings.LastIndex(bad, ".")+5:]
		h.rawExec("UPDATE messages SET signed = ? WHERE seq = ?", bad, seq[2])
		h.rawExec("UPDATE messages SET signed = NULL WHERE seq = ?", seq[3])
		h.rawExec("UPDATE messages SET sender_kind = 'agent', content = ? WHERE seq = ?", "the row's content", seq[4])

		agent := h.layered(bearer("pat", token.KindAgent, ""), "pat")
		got, err := agent.History(ctx, ab2bus.HistoryInput{Channel: "dev"})
		if err != nil || len(got) != 5 {
			t.Fatalf("History = %+v, %v; want five entries", got, err)
		}
		by := map[int64]ab2bus.Message{}
		for _, m := range got {
			by[m.Seq] = m
		}
		if m := by[seq[0]]; m.Content != "original a" || m.Dropped != "" || m.SenderKind != ab2bus.IdentityHuman {
			t.Errorf("untouched row: %+v", m)
		}
		if m := by[seq[1]]; m.Content != "original b" || m.Dropped != "" {
			t.Errorf("content changed: delivered %+v, want the payload's content", m)
		}
		if m := by[seq[2]]; m.Dropped != string(provenance.BadSignature) || m.Content != "" {
			t.Errorf("signed changed: %+v, want a bad_signature drop", m)
		}
		if m := by[seq[3]]; m.Dropped != string(provenance.MissingSignature) || m.Content != "" {
			t.Errorf("signed NULL: %+v, want a missing_signature drop", m)
		}
		if m := by[seq[4]]; m.Dropped != "" || m.SenderKind != ab2bus.IdentityAgent || m.Content != "the row's content" || m.Signed != "" {
			t.Errorf("kind changed to agent: %+v, want an agent message with the row's content", m)
		}
	})
}

// TestAppendAfterRevocation: after a forced renewal through a second manager
// the first manager's human append is the retryable unavailable and succeeds
// after its steps, under a leaf with a new row id; an agent's append in the
// same state succeeds at once.
func TestAppendAfterRevocation(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		h := newHarness(t, e, harnessOptions{signing: true})
		other := h.sibling(harnessOptions{signing: true}) // the second manager, over the same database
		bearer, otherBearer := h.bearerBuses(), other.bearerBuses()
		h.channel("dev", ab2store.KindOrdinary, "pat", everyoneRWA)
		h.human("dana@corp.example")
		h.human("eric@corp.example")
		h.ensureIdentity("pat")
		h.tx(func(ctx context.Context, tx ab2store.Tx) error { return tx.SetAdmin(ctx, "eric@corp.example", true) })
		dana := bearer("dana@corp.example", token.KindHuman, "dana@corp.example")
		agent := bearer("pat", token.KindAgent, "")

		first, err := dana.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "before"})
		if err != nil {
			t.Fatalf("Send before: %v", err)
		}
		oldLeaf := *h.rowOf(first.Seq).LeafID

		if _, err := otherBearer("eric@corp.example", token.KindHuman, "eric@corp.example").RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{}); err != nil {
			t.Fatalf("RotateSigningKey through the second manager: %v", err)
		}
		_, err = dana.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "during"})
		codeOf(t, err, ab2bus.CodeUnavailable)
		var be *ab2bus.Error
		if !errors.As(err, &be) || !be.Retryable {
			t.Fatalf("human append after revocation = %v, want a retryable unavailable", err)
		}
		if _, err := agent.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "an agent's"}); err != nil {
			t.Fatalf("agent append in the same state: %v", err)
		}
		h.mgr.Step(ctx) // the manager's loop: reload (it was told it is behind), then issue
		res, err := dana.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "after"})
		if err != nil {
			t.Fatalf("human append after the manager's steps: %v", err)
		}
		row := h.rowOf(res.Seq)
		if row.LeafID == nil || *row.LeafID == oldLeaf {
			t.Errorf("leaf id %v, want a new row (was %d)", row.LeafID, oldLeaf)
		}
		h.verifyRow(row)
	})
}

// TestLeafExpired (TCP): with the intermediate's key out of reach, so no
// renewal can succeed, and the clock past the leaf's end, a human send is a
// 503 whose Retry-After is absent or a whole number of seconds (no bearer of
// the server's own leaf can be minted or checked any more, so the callers hold
// bearers a healthy replica signed); an agent's send with such a bearer is a
// 201; receive and history answer.
func TestLeafExpired(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		h := newHarness(t, e, harnessOptions{signing: true})
		healthy := h.sibling(harnessOptions{signing: true})
		url, _ := h.bearerSource()
		h.channel("dev", ab2store.KindOrdinary, "pat", everyoneRWA)
		h.human("dana@corp.example")
		h.ensureIdentity("pat")

		// The healthy replica renews at half its leaf's life (84 of 168 hours);
		// its bearers outlive the other replica's leaf.
		healthy.bearerLife = 100 * time.Hour
		healthy.clock.Advance(100 * time.Hour)
		healthy.mgr.Step(ctx)
		_, mint := healthy.bearerSource()
		dana := func() ab2bus.Bus { return h.dial(url, mint("dana@corp.example", token.KindHuman, "dana@corp.example")) }
		agent := h.dial(url, mint("pat", token.KindAgent, ""))

		// No renewal can succeed: the key file is gone. Then the clock passes
		// the leaf's end.
		away := h.fx.KeyFile + ".away"
		if err := os.Rename(h.fx.KeyFile, away); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Rename(away, h.fx.KeyFile) })
		h.clock.Advance(169 * time.Hour)
		if tp, _ := h.mgr.Current(); tp != "" {
			t.Fatalf("the manager still has a current leaf %s", tp)
		}

		var status int
		var retryAfter string
		h.onResponse = func(r *http.Response) { status, retryAfter = r.StatusCode, r.Header.Get("Retry-After") }
		_, err := dana().Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "with no leaf"})
		h.onResponse = nil
		codeOf(t, err, ab2bus.CodeUnavailable)
		var be *ab2bus.Error
		if !errors.As(err, &be) || !be.Retryable {
			t.Errorf("human send with no leaf = %v, want a retryable unavailable", err)
		}
		if _, perr := strconv.ParseUint(retryAfter, 10, 32); status != http.StatusServiceUnavailable || (retryAfter != "" && perr != nil) {
			t.Errorf("human send = %d with Retry-After %q, want 503 and the header absent or whole seconds", status, retryAfter)
		}
		if err := agent.Subscribe(ctx, ab2bus.SubscribeInput{Channel: "dev", From: "oldest"}); err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		if _, err := agent.Send(ctx, ab2bus.SendInput{Channel: "dev", Content: "an agent's"}); err != nil {
			t.Fatalf("agent send with a healthy replica's bearer: %v", err)
		}
		reader := h.layered(agent, "pat")
		sess, err := reader.Open(ctx, ab2bus.OpenSessionInput{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if got, err := reader.History(ctx, ab2bus.HistoryInput{Channel: "dev"}); err != nil || len(got) != 1 {
			t.Fatalf("History = %+v, %v; want the agent's message", got, err)
		}
		if r, err := reader.Receive(ctx, ab2bus.ReceiveInput{Session: sess.ID, IncludeOwn: true}); err != nil || len(r.Messages) != 1 {
			t.Fatalf("Receive = %+v, %v; want the agent's message", r, err)
		}
	})
}

// TestLargestHumanMessage: a 1024 KiB human message is delivered alone, its
// result under 4 MiB; a batch of three human messages near the default limit is
// cut by the size that counts the blobs, not the content alone (section 8).
func TestLargestHumanMessage(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		cfg := core.Defaults()
		cfg.MaxMessageKiB = core.MessageKiBCeiling
		h := newHarness(t, e, harnessOptions{signing: true, cfg: &cfg})
		bearer := h.bearerBuses()
		h.channel("big", ab2store.KindOrdinary, "pat", everyoneRWA)
		h.channel("mid", ab2store.KindOrdinary, "pat", everyoneRWA)
		h.human("dana@corp.example")
		h.ensureIdentity("pat")
		danaBus := bearer("dana@corp.example", token.KindHuman, "dana@corp.example")
		dana := rateFree{h, danaBus}
		agent := h.layered(bearer("pat", token.KindAgent, ""), "pat")
		for _, c := range []string{"big", "mid"} {
			if err := agent.Subscribe(ctx, ab2bus.SubscribeInput{Channel: c, From: "oldest"}); err != nil {
				t.Fatalf("Subscribe: %v", err)
			}
		}
		sess, err := agent.Open(ctx, ab2bus.OpenSessionInput{})
		if err != nil {
			t.Fatal(err)
		}

		// The largest: delivered alone though a small message follows it.
		huge := strings.Repeat("x", 1024*1024-1024) // the envelope limit is 1024 KiB
		if _, err := dana.Send(ctx, ab2bus.SendInput{Channel: "big", Content: huge}); err != nil {
			t.Fatalf("Send of 1024 KiB: %v", err)
		}
		if _, err := dana.Send(ctx, ab2bus.SendInput{Channel: "big", Content: "small"}); err != nil {
			t.Fatal(err)
		}
		r, err := agent.Receive(ctx, ab2bus.ReceiveInput{Session: sess.ID, Channels: []string{"big"}})
		if err != nil || len(r.Messages) != 1 || len(r.Dropped) != 0 || r.Messages[0].Content != huge {
			t.Fatalf("Receive = %d messages, drops %+v, %v; want the 1024 KiB message alone", len(r.Messages), r.Dropped, err)
		}
		if raw, _ := json.Marshal(r); len(raw) >= 4<<20 {
			t.Errorf("the result is %d bytes, want under 4 MiB", len(raw))
		}
		r, err = agent.Receive(ctx, ab2bus.ReceiveInput{Session: sess.ID, Channels: []string{"big"}, Ack: r.Batch})
		if err != nil || len(r.Messages) != 1 || r.Messages[0].Content != "small" {
			t.Fatalf("second Receive = %+v, %v; want the small message", r, err)
		}

		// Three messages whose contents fit the default limit (64 KiB) in all,
		// but whose blobs do not: the batch is cut by the size that counts them.
		const each = 18 * 1024
		for i := 0; i < 3; i++ {
			if _, err := dana.Send(ctx, ab2bus.SendInput{Channel: "mid", Content: strings.Repeat(string(rune('a'+i)), each)}); err != nil {
				t.Fatal(err)
			}
		}
		if 3*each >= 64*1024 {
			t.Fatal("the contents alone must fit the default limit")
		}
		r, err = agent.Receive(ctx, ab2bus.ReceiveInput{Session: sess.ID, Channels: []string{"mid"}})
		if err != nil || len(r.Messages) == 0 || len(r.Messages) >= 3 {
			t.Fatalf("Receive = %d messages, %v; want fewer than three: the blobs count", len(r.Messages), err)
		}
		got := len(r.Messages)
		for got < 3 {
			if r, err = agent.Receive(ctx, ab2bus.ReceiveInput{Session: sess.ID, Channels: []string{"mid"}, Ack: r.Batch}); err != nil || len(r.Messages) == 0 {
				t.Fatalf("Receive = %+v, %v; want the rest", r, err)
			}
			got += len(r.Messages)
		}
		if got != 3 {
			t.Errorf("%d messages delivered in all, want 3", got)
		}
	})
}

// rateFree sends through b and then moves the harness clock a second, so the
// send rate limit never refuses a test that sends in a row.
type rateFree struct {
	h *harness
	b ab2bus.Bus
}

func (r rateFree) Send(ctx context.Context, in ab2bus.SendInput) (ab2bus.SendResult, error) {
	res, err := r.b.Send(ctx, in)
	r.h.clock.Advance(time.Second)
	return res, err
}
