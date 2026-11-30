package bus

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/auth/token"
	ab2bus "github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/dbtest"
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
// task update; a reclaim and the bridge's not-invited text stay unsigned.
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
			if _, err := b.Edit(ctx, ab2bus.EditMemoryInput{ID: *res.MemoryID, Content: strp("fact, edited")}); err != nil {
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
		if _, err := agent.Update(ctx, ab2bus.TaskPatch{ID: made.ID, Description: strp("by the agent")}); err != nil {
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

func strp(s string) *string { return &s }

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
