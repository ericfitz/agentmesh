package bus

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/auth/token"
	ab2bus "github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/dbtest"
	"github.com/ericfitz/agentmesh/internal/provenance"
	ab2store "github.com/ericfitz/agentmesh/internal/store"
)

// trustState is what a forced renewal writes: the leaf rows, the leaf CRLs,
// the trust number and the receipt of key.
type trustState struct {
	leaves   []string
	crls     int
	number   int64
	hasReply bool
}

func (h *harness) trustState(identity, key string) trustState {
	h.t.Helper()
	var s trustState
	h.tx(func(ctx context.Context, tx ab2store.Tx) error {
		ls, err := tx.TrustCertificates(ctx, ab2store.TrustLeaf)
		if err != nil {
			return err
		}
		for _, l := range ls {
			s.leaves = append(s.leaves, l.Thumbprint)
		}
		slices.Sort(s.leaves)
		crls, err := tx.CRLs(ctx)
		if err != nil {
			return err
		}
		s.crls = len(crls)
		if s.number, err = tx.TrustNumber(ctx); err != nil {
			return err
		}
		if key != "" {
			_, s.hasReply, err = tx.Receipt(ctx, identity, key, h.core.NowMs())
		}
		return err
	})
	return s
}

// TestForcedRenewalNeedsHuman: over TCP with real bearers, a forced renewal by
// an administrator agent is forbidden and changes nothing, twice, with and
// without an idempotency key; a human administrator succeeds; a human who is
// not an administrator is forbidden; listing still works for the agent.
func TestForcedRenewalNeedsHuman(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		h := newHarness(t, e, harnessOptions{signing: true})
		bearer := h.bearerBuses()
		h.admin("root")
		h.human("eric@corp.example")
		h.human("hal@corp.example")
		h.tx(func(ctx context.Context, tx ab2store.Tx) error { return tx.SetAdmin(ctx, "eric@corp.example", true) })

		agentAdmin := bearer("root", token.KindAgent, "")
		before := h.trustState("root", "k1")
		for i := 0; i < 2; i++ {
			for _, key := range []string{"", "k1"} {
				_, err := agentAdmin.RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{IdempotencyKey: key})
				codeOf(t, err, ab2bus.CodeForbidden)
				if got := h.trustState("root", "k1"); !equalTrust(got, before) {
					t.Fatalf("round %d key %q: a refused renewal changed the store: %+v, was %+v", i, key, got, before)
				}
			}
		}
		// The agent's bearer claimed agent while the row is an administrator: an
		// agent bearer for the human administrator's identity is refused too.
		_, err := bearer("eric@corp.example", token.KindAgent, "").RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{})
		codeOf(t, err, ab2bus.CodeForbidden)

		if list, err := agentAdmin.ListSigningKeys(ctx); err != nil || len(list.Keys) == 0 {
			t.Fatalf("ListSigningKeys by the administrator agent = %+v, %v", list, err)
		}

		_, err = bearer("hal@corp.example", token.KindHuman, "hal@corp.example").RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{})
		codeOf(t, err, ab2bus.CodeForbidden)
		if got := h.trustState("root", "k1"); !equalTrust(got, before) {
			t.Fatalf("a refused renewal by a human non-administrator changed the store: %+v, was %+v", got, before)
		}

		rot, err := bearer("eric@corp.example", token.KindHuman, "eric@corp.example").RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{})
		if err != nil || rot.Current.Thumbprint == "" {
			t.Fatalf("RotateSigningKey by a human administrator = %+v, %v", rot, err)
		}
		if got := h.trustState("root", "k1"); equalTrust(got, before) {
			t.Fatal("the human administrator's renewal changed nothing")
		}
	})
}

func equalTrust(a, b trustState) bool {
	return slices.Equal(a.leaves, b.leaves) && a.crls == b.crls && a.number == b.number && a.hasReply == b.hasReply
}

// renewalFix is a signing harness and a second manager on the same database,
// each with a human message of its own; the shared setup of the forced
// renewal tests.
type renewalFix struct {
	h, other *harness
	bearer   func(identity, kind, email string) ab2bus.Bus
	admin    ab2bus.Bus // the human administrator's bus on h
	dana     ab2bus.Bus // a human, on h
	agent    ab2bus.Bus // pat, on h
}

func newRenewalFix(t *testing.T, e dbtest.Engine) *renewalFix {
	t.Helper()
	h := newHarness(t, e, harnessOptions{signing: true})
	f := &renewalFix{h: h, other: h.sibling(harnessOptions{signing: true}), bearer: h.bearerBuses()}
	h.channel("dev", ab2store.KindOrdinary, "pat", everyoneRWA)
	h.channel("notes", ab2store.KindMemory, "pat", everyoneRWA)
	h.channel("todo", ab2store.KindTasks, "pat", everyoneRWA)
	h.human("dana@corp.example")
	h.human("eric@corp.example")
	h.ensureIdentity("pat")
	h.tx(func(ctx context.Context, tx ab2store.Tx) error { return tx.SetAdmin(ctx, "eric@corp.example", true) })
	f.admin = f.bearer("eric@corp.example", token.KindHuman, "eric@corp.example")
	f.dana = f.bearer("dana@corp.example", token.KindHuman, "dana@corp.example")
	f.agent = f.bearer("pat", token.KindAgent, "")
	return f
}

// TestForcedRenewalDrops: with human messages under two leaves (one of them a
// memory revision) a forced renewal reports human_messages for each leaf;
// afterwards those messages are dropped with revoked on receive, history and
// search, every agent message reads as before, and GetMemory, Revisions and
// the task reads answer the same as before (Decision 44).
func TestForcedRenewalDrops(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		f := newRenewalFix(t, e)
		h := f.h
		otherDana := f.other.bearerBuses()("dana@corp.example", token.KindHuman, "dana@corp.example")

		if err := f.agent.Subscribe(ctx, ab2bus.SubscribeInput{Channel: "dev", From: "oldest"}); err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		// The reader's layer is pinned now, before the renewal: its CRLs come
		// in band with the next receive.
		reader := h.layered(f.agent, "pat")
		sess, err := reader.Open(ctx, ab2bus.OpenSessionInput{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		send := func(b ab2bus.Bus, ch, content string) ab2bus.SendResult {
			t.Helper()
			res, err := b.Send(ctx, ab2bus.SendInput{Channel: ch, Content: content})
			if err != nil {
				t.Fatalf("Send %q: %v", content, err)
			}
			return res
		}
		humanA := send(f.dana, "dev", "human under leaf A, rate")
		mem := send(f.dana, "notes", "a human's memory")
		humanB := send(otherDana, "dev", "human under leaf B, rate")
		agentMsg := send(f.agent, "dev", "an agent's, rate")
		task, err := f.dana.Create(ctx, ab2bus.TaskCreateInput{Channel: "todo", Subject: "by a human"})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		leafA, leafB := h.rowOf(humanA.Seq).LeafID, h.rowOf(humanB.Seq).LeafID
		if leafA == nil || leafB == nil || *leafA == *leafB {
			t.Fatalf("leaf ids %v and %v: want two different leaves", leafA, leafB)
		}
		memBefore, err := f.agent.GetMemory(ctx, *mem.MemoryID)
		if err != nil {
			t.Fatal(err)
		}
		revsBefore, err := f.agent.Revisions(ctx, *mem.MemoryID)
		if err != nil {
			t.Fatal(err)
		}
		taskBefore, err := f.agent.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		listBefore, err := f.agent.List(ctx, ab2bus.TaskListInput{Channel: "todo"})
		if err != nil {
			t.Fatal(err)
		}
		// Before the renewal everything verifies.
		before, err := reader.History(ctx, ab2bus.HistoryInput{Channel: "dev"})
		if err != nil || len(before) != 3 {
			t.Fatalf("History before = %+v, %v; want 3", before, err)
		}
		for _, m := range before {
			if m.Dropped != "" {
				t.Fatalf("history before the renewal dropped %+v", m)
			}
		}

		rot, err := f.admin.RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{})
		if err != nil {
			t.Fatalf("RotateSigningKey: %v", err)
		}
		counts := map[string]int64{}
		for _, r := range rot.Revoked {
			counts[r.Thumbprint] = r.HumanMessages
		}
		var total int64
		for _, n := range counts {
			total += n
		}
		if len(rot.Revoked) < 2 || total != 4 { // A: a message, a memory revision, a task row; B: one: 4 messages
			t.Errorf("rotation revoked %+v, want human_messages summing to 4 over at least two leaves", rot.Revoked)
		}

		// The layer learns the CRLs from the receive's in-band bundle; history
		// and search then read the store the receive refreshed. (A layer
		// refreshes CRLs only on a receive bundle, Open or a Lag failure, so a
		// test that reads history first must rebuild the layer or receive
		// first: Plan ruling P6.)
		got, err := reader.Receive(ctx, ab2bus.ReceiveInput{Session: sess.ID, IncludeOwn: true})
		if err != nil {
			t.Fatal(err)
		}
		drop := map[int64]string{}
		for _, d := range got.Dropped {
			drop[d.Seq] = d.Reason
		}
		if len(got.Messages) != 1 || got.Messages[0].Seq != agentMsg.Seq || len(drop) != 2 ||
			drop[humanA.Seq] != string(provenance.Revoked) || drop[humanB.Seq] != string(provenance.Revoked) {
			t.Errorf("Receive after = messages %v, drops %+v; want the agent's message and revoked for %d and %d", recvSeqs(got), got.Dropped, humanA.Seq, humanB.Seq)
		}
		hist, err := reader.History(ctx, ab2bus.HistoryInput{Channel: "dev"})
		if err != nil {
			t.Fatal(err)
		}
		hit, err := reader.Search(ctx, ab2bus.SearchInput{Query: "rate"})
		if err != nil {
			t.Fatal(err)
		}
		revoked := string(provenance.Revoked)
		reasons := map[int64]string{}
		for _, m := range hist {
			reasons[m.Seq] = m.Dropped
		}
		if reasons[humanA.Seq] != revoked || reasons[humanB.Seq] != revoked || reasons[agentMsg.Seq] != "" {
			t.Errorf("history drops = %v, want revoked for %d and %d only", reasons, humanA.Seq, humanB.Seq)
		}
		hits := map[int64]string{}
		for _, hh := range hit.Hits {
			hits[hh.Seq] = hh.Dropped
		}
		if hits[humanA.Seq] != revoked || hits[humanB.Seq] != revoked || hits[agentMsg.Seq] != "" || len(hits) != 3 {
			t.Errorf("search drops = %v, want revoked for %d and %d only", hits, humanA.Seq, humanB.Seq)
		}
		// Decision 44: the reads that never verify answer the same.
		memAfter, err := f.agent.GetMemory(ctx, *mem.MemoryID)
		if err != nil || !reflect.DeepEqual(memAfter, memBefore) {
			t.Errorf("GetMemory after = %+v, %v; before %+v", memAfter, err, memBefore)
		}
		revsAfter, err := f.agent.Revisions(ctx, *mem.MemoryID)
		if err != nil || !reflect.DeepEqual(revsAfter, revsBefore) {
			t.Errorf("Revisions after = %+v, %v; before %+v", revsAfter, err, revsBefore)
		}
		taskAfter, err := f.agent.GetTask(ctx, task.ID)
		if err != nil || !reflect.DeepEqual(taskAfter, taskBefore) {
			t.Errorf("GetTask after = %+v, %v; before %+v", taskAfter, err, taskBefore)
		}
		listAfter, err := f.agent.List(ctx, ab2bus.TaskListInput{Channel: "todo"})
		if err != nil || !reflect.DeepEqual(listAfter, listBefore) {
			t.Errorf("task List after = %+v, %v; before %+v", listAfter, err, listBefore)
		}
	})
}

// TestNoStoredRowVerified (section 4.7): after a forced renewal a memory edit
// and a task update on the human's revisions succeed, and a claim and a
// release likewise: no write path verifies a stored row.
func TestNoStoredRowVerified(t *testing.T) {
	dbtest.ForEachEngine(t, func(t *testing.T, e dbtest.Engine) {
		ctx := context.Background()
		f := newRenewalFix(t, e)
		mem, err := f.dana.Send(ctx, ab2bus.SendInput{Channel: "notes", Content: "a human's memory"})
		if err != nil {
			t.Fatal(err)
		}
		task, err := f.dana.Create(ctx, ab2bus.TaskCreateInput{Channel: "todo", Subject: "by a human"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.admin.RotateSigningKey(ctx, ab2bus.RotateSigningKeyInput{}); err != nil {
			t.Fatalf("RotateSigningKey: %v", err)
		}
		if _, err := f.agent.Edit(ctx, ab2bus.EditMemoryInput{ID: *mem.MemoryID, Content: strp("edited by an agent")}); err != nil {
			t.Fatalf("Edit after the renewal: %v", err)
		}
		if _, err := f.agent.Update(ctx, ab2bus.TaskPatch{ID: task.ID, Description: strp("updated by an agent")}); err != nil {
			t.Fatalf("Update after the renewal: %v", err)
		}
		if _, err := f.agent.Claim(ctx, ab2bus.TaskClaimInput{ID: task.ID, LeasedUntil: f.h.taskLeaseIn(time.Hour)}); err != nil {
			t.Fatalf("Claim after the renewal: %v", err)
		}
		if _, err := f.agent.Release(ctx, ab2bus.TaskReleaseInput{ID: task.ID}); err != nil {
			t.Fatalf("Release after the renewal: %v", err)
		}
		// The renewed manager signs a human's write again at once.
		if _, err := f.dana.Update(ctx, ab2bus.TaskPatch{ID: task.ID, Description: strp("by the human")}); err != nil {
			t.Fatalf("a human's Update after the renewal: %v", err)
		}
		f.h.checkEveryRow()
	})
}
