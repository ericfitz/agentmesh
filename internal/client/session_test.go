package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/provenance"
	"github.com/ericfitz/agentmesh/internal/sessionstate"
)

// sessEnv is a layer with the session rules on, a fake clock at h.now and a
// state file for session "s1" (identity agent-1, profile lab).
type sessEnv struct {
	*layerEnv
	h      hierarchy
	nowMs  int64
	opened int64
}

func newSessEnv(t *testing.T, opened int64) *sessEnv {
	t.Helper()
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true, rules: true, now: func() time.Time { return h.now }})
	s := &sessEnv{layerEnv: e, h: h, nowMs: h.now.UnixMilli()}
	if opened == 0 {
		opened = s.nowMs - 10_000
	}
	s.opened = opened
	s.writeState(t, "s1", "agent-1", "lab", opened)
	return s
}

func (s *sessEnv) writeState(t *testing.T, session, identity, profile string, opened int64) {
	t.Helper()
	f := sessionstate.File{Session: session, Identity: identity, Profile: profile, OpenedAt: opened, HarnessPID: 1, MCPPID: 2}
	if err := sessionstate.Write(s.dataDir, f); err != nil {
		t.Fatal(err)
	}
}

func (s *sessEnv) state(t *testing.T) sessionstate.File {
	t.Helper()
	f, err := sessionstate.Read(s.dataDir, "s1")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (s *sessEnv) human(t *testing.T, seq, ts int64, mods ...func(*provenance.Payload)) bus.Message {
	t.Helper()
	p := s.h.basePayload()
	p.Seq, p.TS = seq, ts
	for _, m := range mods {
		m(&p)
	}
	return s.h.message(t, p, true)
}

func agentMsg(seq int64, reply *int64) bus.Message {
	return bus.Message{Seq: seq, Channel: "ops", Sender: "bot", SenderKind: bus.IdentityAgent, Content: "x", ReplyTo: reply, ChannelID: 3}
}

func replyTo(n int64) func(*provenance.Payload) {
	return func(p *provenance.Payload) { p.ReplyTo = &n }
}

func slackTS(ms int64) string { return fmt.Sprintf("%010d.%06d", ms/1000, (ms%1000)*1000) }

func slackOf(ts int64, chID int64) func(*provenance.Payload) {
	return func(p *provenance.Payload) {
		p.ChannelID = chID
		p.Origin = provenance.Origin{Source: provenance.SourceSlack, Email: "dana@example.com", SlackUser: "U1", SlackTS: slackTS(ts)}
	}
}

func (s *sessEnv) receiveOn(t *testing.T, l bus.Bus, in *fakeInner, token string, ms ...bus.Message) bus.ReceiveResult {
	t.Helper()
	in.recv = bus.ReceiveResult{Messages: append([]bus.Message(nil), ms...), Batch: token}
	r, err := l.Receive(context.Background(), bus.ReceiveInput{Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (s *sessEnv) receive(t *testing.T, token string, ms ...bus.Message) bus.ReceiveResult {
	return s.receiveOn(t, s.l, s.inner, token, ms...)
}

func seqsOf(ms []bus.Message) []int64 {
	out := []int64{}
	for _, m := range ms {
		out = append(out, m.Seq)
	}
	return out
}

func wantSeqs(t *testing.T, where string, ms []bus.Message, want ...int64) {
	t.Helper()
	got := seqsOf(ms)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%s: seqs %v, want %v", where, got, want)
	}
}

func wantDropped(t *testing.T, r bus.ReceiveResult, reasons ...string) {
	t.Helper()
	var got []string
	for _, d := range r.Dropped {
		got = append(got, d.Reason)
	}
	if fmt.Sprint(got) != fmt.Sprint(reasons) {
		t.Fatalf("dropped %v, want %v", got, reasons)
	}
}

func provLog(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "logs", "provenance.log"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(b)
}

func TestBeforeSession(t *testing.T) {
	s := newSessEnv(t, 0)
	r := s.receive(t, "t1", s.human(t, 1, s.opened-1), s.human(t, 2, s.opened))
	wantSeqs(t, "receive", r.Messages, 2)
	wantDropped(t, r, "before_session")
}

func TestBeforeSessionReported(t *testing.T) {
	s := newSessEnv(t, 0)
	r := s.receive(t, "t1", s.human(t, 7, s.opened-1))
	if len(r.Messages) != 0 || len(r.Dropped) != 1 {
		t.Fatalf("%+v", r)
	}
	if d := r.Dropped[0]; d.Channel != "ops" || d.Seq != 7 || d.Reason != "before_session" {
		t.Fatalf("%+v", d)
	}
	if !strings.Contains(provLog(t, s.dataDir), "before_session") {
		t.Fatalf("no log line: %q", provLog(t, s.dataDir))
	}
}

// A resume keeps the file as it is (the MCP server rewrites it with the same
// opened_at); a new session id gets a new open time.
func TestResumedSessionKeepsOpenTime(t *testing.T) {
	s := newSessEnv(t, 0)
	s.receive(t, "t1", s.human(t, 1, s.opened+5))
	s.writeState(t, "s1", "agent-1", "lab", s.opened) // the resume rewrite
	r := s.receive(t, "t2", s.human(t, 2, s.opened-1), s.human(t, 3, s.opened))
	wantSeqs(t, "resumed", r.Messages, 3)
	wantDropped(t, r, "before_session")
	if f := s.state(t); len(f.Known) != 2 || f.OpenedAt != s.opened {
		t.Fatalf("%+v", f)
	}
}

func TestNewSessionIDHasNewOpenTime(t *testing.T) {
	s := newSessEnv(t, 0)
	s.writeState(t, "s2", "agent-1", "lab", s.opened+5000)
	ts := s.opened + 1000
	r1 := s.receive(t, "t1", s.human(t, 1, ts))
	wantSeqs(t, "s1", r1.Messages, 1)
	s.inner.recv = bus.ReceiveResult{Messages: []bus.Message{s.human(t, 1, ts)}, Batch: "t1"}
	r2, err := s.l.Receive(context.Background(), bus.ReceiveInput{Session: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, "s2", r2.Messages)
	wantDropped(t, r2, "before_session")
}

func TestRepeatSilent(t *testing.T) {
	s := newSessEnv(t, 0)
	m := s.human(t, 1, s.nowMs)
	wantSeqs(t, "first", s.receive(t, "t1", m).Messages, 1)
	r := s.receive(t, "t2", m)
	if len(r.Messages) != 0 || len(r.Dropped) != 0 || r.Batch != "t2" {
		t.Fatalf("%+v", r)
	}
	if got := provLog(t, s.dataDir); got != "" {
		t.Fatalf("a repeat was logged: %q", got)
	}
}

func TestRedeliveredBatchDeliveredAgain(t *testing.T) {
	s := newSessEnv(t, 0)
	m := s.human(t, 1, s.nowMs)
	wantSeqs(t, "first", s.receive(t, "t1", m).Messages, 1)
	wantSeqs(t, "second", s.receive(t, "t1", m).Messages, 1)
}

func TestRedeliveryShowsFewer(t *testing.T) {
	s := newSessEnv(t, 0)
	m1, m2 := s.human(t, 1, s.nowMs), s.human(t, 2, s.nowMs)
	s.receive(t, "t1", m1, m2)
	wantSeqs(t, "redelivery", s.receive(t, "t1", m1).Messages, 1)
	if p := s.state(t).Pending; p == nil || p.Token != "t1" || len(p.Human) != 2 {
		t.Fatalf("pending %+v", p)
	}
	r := s.receive(t, "t2", m1, m2)
	if len(r.Messages) != 0 || len(r.Dropped) != 0 {
		t.Fatalf("both were seen: %+v", r)
	}
	if n := len(s.state(t).HumanSeen); n != 2 {
		t.Fatalf("human_seen has %d", n)
	}
}

func TestRewind(t *testing.T) {
	s := newSessEnv(t, 0)
	h1, h2 := s.human(t, 1, s.nowMs), s.human(t, 2, s.nowMs)
	s.receive(t, "t1", h1, h2)
	r := s.receive(t, "t3", h1, h2, agentMsg(10, nil), agentMsg(11, nil), agentMsg(12, nil))
	wantSeqs(t, "rewind", r.Messages, 10, 11, 12)
	wantDropped(t, r)
}

func TestSameSeqOtherTS(t *testing.T) {
	s := newSessEnv(t, 0)
	s.receive(t, "t1", s.human(t, 9, s.nowMs))
	r := s.receive(t, "t2", s.human(t, 9, s.nowMs+1000))
	wantSeqs(t, "other ts", r.Messages, 9)
	wantDropped(t, r)
}

func TestTwoInOneBatch(t *testing.T) {
	s := newSessEnv(t, 0)
	m := s.human(t, 1, s.nowMs)
	r := s.receive(t, "t1", m, m)
	wantSeqs(t, "one batch", r.Messages, 1)
	wantDropped(t, r)
}

func TestAckLostElsewhere(t *testing.T) {
	s := newSessEnv(t, 0)
	id := sessionstate.Seen{Kind: "api", Seq: 1, TS: s.nowMs}
	if _, err := sessionstate.UpdateDelivery(s.dataDir, "s1", func(_ sessionstate.File, d *sessionstate.Delivery) error {
		d.Pending = &sessionstate.Batch{Token: "t1", Human: []sessionstate.Seen{id}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r := s.receive(t, "t2", s.human(t, 1, s.nowMs))
	if len(r.Messages) != 0 || len(r.Dropped) != 0 {
		t.Fatalf("%+v", r)
	}
	f := s.state(t)
	if len(f.HumanSeen) != 1 || f.HumanSeen[0] != id || f.Pending.Token != "t2" {
		t.Fatalf("%+v", f.Delivery)
	}
}

func TestAnswerWithoutTokenMovesNothing(t *testing.T) {
	s := newSessEnv(t, 0)
	s.receive(t, "t1", s.human(t, 1, s.nowMs))
	before := s.state(t).Delivery
	r := s.receive(t, "")
	if len(r.Messages) != 0 {
		t.Fatalf("%+v", r)
	}
	after := s.state(t).Delivery
	if !reflect.DeepEqual(before, after) || len(after.HumanSeen) != 0 || after.Pending.Token != "t1" {
		t.Fatalf("before %+v after %+v", before, after)
	}
}

func TestPostdated(t *testing.T) {
	s := newSessEnv(t, 0)
	r := s.receive(t, "t1", s.human(t, 1, s.nowMs+61_000), s.human(t, 2, s.nowMs+59_000))
	wantSeqs(t, "clock", r.Messages, 2)
	wantDropped(t, r, "postdated")
}

func TestPostdatedReportedEveryTime(t *testing.T) {
	s := newSessEnv(t, 0)
	ms := []bus.Message{s.human(t, 1, s.nowMs+120_000), s.human(t, 2, s.nowMs+120_000), s.human(t, 3, s.nowMs+120_000)}
	r := s.receive(t, "t1", ms...)
	wantDropped(t, r, "postdated", "postdated", "postdated")
	r = s.receive(t, "t2", ms...)
	wantDropped(t, r, "postdated", "postdated", "postdated")
	if f := s.state(t); len(f.HumanSeen) != 0 {
		t.Fatalf("a postdated message entered the seen set: %+v", f.HumanSeen)
	}
}

func TestNoSessionState(t *testing.T) {
	check := func(t *testing.T, s *sessEnv, session string) {
		t.Helper()
		s.inner.recv = bus.ReceiveResult{Messages: []bus.Message{s.human(t, 1, s.nowMs), agentMsg(2, nil)}, Batch: "t1"}
		r, err := s.l.Receive(context.Background(), bus.ReceiveInput{Session: session})
		if err != nil {
			t.Fatal(err)
		}
		wantSeqs(t, "delivered", r.Messages, 2)
		wantDropped(t, r, "no_session_state")
	}
	t.Run("no file", func(t *testing.T) {
		s := newSessEnv(t, 0)
		check(t, s, "gone")
		if _, err := os.Stat(filepath.Join(sessionstate.Dir(s.dataDir), "gone.json")); err == nil {
			t.Fatal("a file was created")
		}
	})
	t.Run("empty session", func(t *testing.T) {
		check(t, newSessEnv(t, 0), "")
	})
	for _, c := range []struct{ name, id, profile string }{{"other identity", "someone", "lab"}, {"other profile", "agent-1", "other"}} {
		t.Run(c.name, func(t *testing.T) {
			s := newSessEnv(t, 0)
			s.writeState(t, "s2", c.id, c.profile, s.opened)
			before, _ := os.ReadFile(filepath.Join(sessionstate.Dir(s.dataDir), "s2.json"))
			check(t, s, "s2")
			after, _ := os.ReadFile(filepath.Join(sessionstate.Dir(s.dataDir), "s2.json"))
			if string(before) != string(after) {
				t.Fatal("the file was written")
			}
		})
	}
}

func TestHumanSignInAppliesNoRules(t *testing.T) {
	h := newHierarchy(t)
	e := newLayerEnv(t, layerCfg{h: h, inters: true, now: func() time.Time { return h.now }})
	s := &sessEnv{layerEnv: e, h: h, nowMs: h.now.UnixMilli()}
	old := s.human(t, 1, s.nowMs-3_000_000) // before any session would have opened
	s.receive(t, "t1", old)
	r := s.receive(t, "t2", old, s.human(t, 2, s.nowMs+120_000))
	wantSeqs(t, "no rules", r.Messages, 1, 2)
	for _, m := range r.Messages {
		if m.InContext != nil {
			t.Fatalf("in_context set: %+v", m)
		}
	}
	if _, err := os.Stat(sessionstate.Dir(s.dataDir)); err == nil {
		t.Fatal("a session directory was made")
	}
}

func TestHistoryAndSearchApplyNoRules(t *testing.T) {
	s := newSessEnv(t, 0)
	before := s.state(t)
	old := s.human(t, 1, s.opened-5000)
	p := s.run(t, old)
	for _, ms := range [][]bus.Message{p.hist, p.searchMessages()} {
		if len(ms) != 1 || ms[0].Dropped != "" || ms[0].InContext != nil || ms[0].Seq != 1 {
			t.Fatalf("%+v", ms)
		}
	}
	if len(p.recv.Messages) != 0 { // receive applies the rules
		t.Fatalf("%+v", p.recv)
	}
	if after := s.state(t); len(after.Known) != 0 || len(after.HumanSeen) != len(before.HumanSeen) {
		t.Fatalf("history or search wrote the state: %+v", after.Delivery)
	}
}

func TestSlackReingestDropped(t *testing.T) {
	s := newSessEnv(t, 0)
	post := s.nowMs - 5000
	first := s.human(t, 5, s.nowMs-1000, slackOf(post, 3))
	again := s.human(t, 6, s.nowMs, slackOf(post, 3))
	wantSeqs(t, "first", s.receive(t, "t1", first).Messages, 5)
	r := s.receive(t, "t2", again)
	if len(r.Messages) != 0 || len(r.Dropped) != 0 {
		t.Fatalf("a taken Slack post came again: %+v", r)
	}
	// A session opened after the Slack timestamp: before_session.
	s.writeState(t, "s2", "agent-1", "lab", post+1)
	s.inner.recv = bus.ReceiveResult{Messages: []bus.Message{again}, Batch: "t1"}
	r2, err := s.l.Receive(context.Background(), bus.ReceiveInput{Session: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	wantDropped(t, r2, "before_session")
}

func TestSlackCatchUp(t *testing.T) {
	s := newSessEnv(t, 0)
	post := s.opened - 2000 // posted before the session opened
	late := s.human(t, 5, s.opened+1000, slackOf(post, 3))
	r := s.receive(t, "t1", late)
	wantDropped(t, r, "before_session")
	// A session open since before the post takes it once.
	s.writeState(t, "s2", "agent-1", "lab", post-1000)
	in := func(token string) bus.ReceiveResult {
		s.inner.recv = bus.ReceiveResult{Messages: []bus.Message{late}, Batch: token}
		r, err := s.l.Receive(context.Background(), bus.ReceiveInput{Session: "s2"})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	wantSeqs(t, "s2 first", in("t1").Messages, 5)
	if r := in("t2"); len(r.Messages) != 0 || len(r.Dropped) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestSlackTwoCopiesOneBatch(t *testing.T) {
	s := newSessEnv(t, 0)
	post := s.nowMs - 5000
	a := s.human(t, 5, s.nowMs-1000, slackOf(post, 3))
	b := s.human(t, 6, s.nowMs, slackOf(post, 3))
	r := s.receive(t, "t1", a, b)
	wantSeqs(t, "one", r.Messages, 5)
	wantDropped(t, r)
}

func TestKindsDoNotCollide(t *testing.T) {
	s := newSessEnv(t, 0)
	ts := s.nowMs
	// An api message numbered like a Slack entry's channel id.
	if _, err := sessionstate.UpdateDelivery(s.dataDir, "s1", func(_ sessionstate.File, d *sessionstate.Delivery) error {
		d.HumanSeen = []sessionstate.Seen{{Kind: "slack", Channel: 1794096000, SlackTS: slackTS(ts)}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, "api", s.receive(t, "t1", s.human(t, 1794096000, ts, func(p *provenance.Payload) { p.ChannelID = 1794096000 })).Messages, 1794096000)
	// A Slack message whose channel id and time read like an api entry.
	if _, err := sessionstate.UpdateDelivery(s.dataDir, "s1", func(_ sessionstate.File, d *sessionstate.Delivery) error {
		d.HumanSeen = []sessionstate.Seen{{Kind: "api", Seq: 1794096000, TS: ts - 100}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, "slack", s.receive(t, "t2", s.human(t, 3, ts, slackOf(ts-100, 1794096000))).Messages, 3)
}

func inCtx(t *testing.T, m bus.Message) bool {
	t.Helper()
	if m.InContext == nil {
		t.Fatalf("no in_context on %+v", m)
	}
	return *m.InContext
}

func TestSlackKnownUsesSeq(t *testing.T) {
	s := newSessEnv(t, 0)
	s.receive(t, "t1", s.human(t, 7, s.nowMs-1000, slackOf(s.nowMs-2000, 3)))
	r := s.receive(t, "t2", s.human(t, 8, s.nowMs, replyTo(7)))
	if len(r.Messages) != 1 || !inCtx(t, r.Messages[0]) {
		t.Fatalf("%+v", r)
	}
}

func TestInContext(t *testing.T) {
	s := newSessEnv(t, 0)
	s.inner.sendSeq = 30
	if _, err := s.l.Send(context.Background(), bus.SendInput{Channel: "ops", Content: "mine", Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	// t1: an agent message, a human message, and a reply to the agent's in one batch.
	r := s.receive(t, "t1", agentMsg(20, nil), s.human(t, 21, s.nowMs), s.human(t, 22, s.nowMs, replyTo(20)), s.human(t, 23, s.nowMs, replyTo(22)))
	wantSeqs(t, "t1", r.Messages, 20, 21, 22, 23)
	if r.Messages[0].InContext != nil {
		t.Fatal("an agent message carries in_context")
	}
	for i := 1; i < 4; i++ {
		if !inCtx(t, r.Messages[i]) {
			t.Fatalf("message %d: not in context", r.Messages[i].Seq)
		}
	}
	// A reply to a message delivered to the session before, one it sent, and one it never saw.
	r = s.receive(t, "t2",
		s.human(t, 40, s.nowMs), // no reply_to
		s.human(t, 41, s.nowMs, replyTo(21)),
		s.human(t, 42, s.nowMs, replyTo(30)),
		s.human(t, 43, s.nowMs, replyTo(999)))
	want := []bool{true, true, true, false}
	wantSeqs(t, "t2", r.Messages, 40, 41, 42, 43)
	for i, m := range r.Messages {
		if inCtx(t, m) != want[i] {
			t.Fatalf("seq %d in_context = %v", m.Seq, !want[i])
		}
	}
	// A dropped message's seq is not known.
	r = s.receive(t, "t3", s.human(t, 50, s.opened-1), s.human(t, 51, s.nowMs, replyTo(50)))
	wantSeqs(t, "t3", r.Messages, 51)
	if inCtx(t, r.Messages[0]) {
		t.Fatal("a reply to a dropped message is in context")
	}
}

func TestInContextKnownCap(t *testing.T) {
	s := newSessEnv(t, 0)
	if _, err := sessionstate.UpdateDelivery(s.dataDir, "s1", func(_ sessionstate.File, d *sessionstate.Delivery) error {
		for i := int64(0); i < sessionstate.MaxKnown; i++ {
			d.Known = append(d.Known, 1000+i)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var agents []bus.Message
	for i := int64(0); i < 5; i++ {
		agents = append(agents, agentMsg(9000+i, nil))
	}
	s.receive(t, "t1", agents...)
	f := s.state(t)
	if len(f.Known) != sessionstate.MaxKnown || f.Known[0] != 1005 || f.Known[len(f.Known)-1] != 9004 {
		t.Fatalf("known %d, first %d", len(f.Known), f.Known[0])
	}
	r := s.receive(t, "t2", s.human(t, 60, s.nowMs, replyTo(1000)), s.human(t, 61, s.nowMs, replyTo(1005)))
	wantSeqs(t, "t2", r.Messages, 60, 61)
	if inCtx(t, r.Messages[0]) || !inCtx(t, r.Messages[1]) {
		t.Fatal("the cap was not applied")
	}
}

func TestKnownHasNoDuplicates(t *testing.T) {
	s := newSessEnv(t, 0)
	s.receive(t, "t1", agentMsg(20, nil), agentMsg(21, nil))
	s.receive(t, "t1", agentMsg(20, nil), agentMsg(21, nil)) // a redelivery
	if k := s.state(t).Known; fmt.Sprint(k) != "[20 21]" {
		t.Fatalf("known %v", k)
	}
}

func TestSendRecordsKnown(t *testing.T) {
	s := newSessEnv(t, 0)
	s.inner.sendSeq = 31
	if _, err := s.l.Send(context.Background(), bus.SendInput{Channel: "ops", Content: "x", Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	if k := s.state(t).Known; fmt.Sprint(k) != "[31]" {
		t.Fatalf("known %v", k)
	}
	// No session, a session with no file, a file of another identity: nothing recorded, no failure.
	s.writeState(t, "s2", "other", "lab", s.opened)
	for _, sess := range []string{"", "gone", "s2"} {
		if _, err := s.l.Send(context.Background(), bus.SendInput{Channel: "ops", Content: "x", Session: sess}); err != nil {
			t.Fatalf("session %q: %v", sess, err)
		}
	}
	if f, _ := sessionstate.Read(s.dataDir, "s2"); len(f.Known) != 0 {
		t.Fatalf("%+v", f.Known)
	}
}

func TestAllDroppedBatchStillAcks(t *testing.T) {
	s := newSessEnv(t, 0)
	bad := s.human(t, 1, s.nowMs)
	bad.Signed = "not.a.jws"
	r := s.receive(t, "t1", bad)
	if len(r.Messages) != 0 || r.Batch != "t1" || len(r.Dropped) != 1 {
		t.Fatalf("%+v", r)
	}
	// The next receive with the token as Ack reaches the server.
	if _, err := s.l.Receive(context.Background(), bus.ReceiveInput{Session: "s1", Ack: r.Batch}); err != nil {
		t.Fatal(err)
	}
	if got := s.inner.acks[len(s.inner.acks)-1]; got != "t1" {
		t.Fatalf("ack %q", got)
	}
	// And a batch whose only human message fails a session rule.
	r = s.receive(t, "t2", s.human(t, 2, s.opened-1))
	if len(r.Messages) != 0 || r.Batch != "t2" || len(r.Dropped) != 1 {
		t.Fatalf("%+v", r)
	}
	if p := s.state(t).Pending; p == nil || p.Token != "t2" {
		t.Fatalf("pending %+v", p)
	}
}

func TestTwoProcessesOneSession(t *testing.T) {
	s := newSessEnv(t, 0)
	otherInner := &fakeInner{}
	l2 := NewLayer(otherInner, LayerOptions{
		Store: s.store, DataDir: s.dataDir, Profile: "lab", Identity: "agent-1", SessionRules: true,
		Now: func() time.Time { return s.h.now }, Expect: s.l.exp,
	})
	m1, m2, m3 := s.human(t, 1, s.nowMs), s.human(t, 2, s.nowMs), s.human(t, 3, s.nowMs)
	delivered := map[int64]int{}
	count := func(r bus.ReceiveResult) {
		for _, m := range r.Messages {
			delivered[m.Seq]++
		}
	}
	count(s.receive(t, "t1", m1))
	count(s.receiveOn(t, l2, otherInner, "t2", m1, m2))
	count(s.receive(t, "t3", m2, m3))
	count(s.receiveOn(t, l2, otherInner, "t4", m1, m2, m3))
	for seq, n := range delivered {
		if n != 1 {
			t.Fatalf("seq %d delivered %d times: %v", seq, n, delivered)
		}
	}
	if len(delivered) != 3 {
		t.Fatalf("%v", delivered)
	}
	if f := s.state(t); len(f.HumanSeen) != 3 || f.Pending.Token != "t4" {
		t.Fatalf("%+v", f.Delivery)
	}
}

func (f *fakeInner) Send(context.Context, bus.SendInput) (bus.SendResult, error) {
	return bus.SendResult{Seq: f.sendSeq}, nil
}

// TestOpenedAtZeroRefused: a state file whose opened_at is 0 is bad state, so
// the session rules treat it as no state (and write nothing).
func TestOpenedAtZeroRefused(t *testing.T) {
	s := newSessEnv(t, 0)
	s.writeState(t, "s2", "agent-1", "lab", 0)
	path := filepath.Join(sessionstate.Dir(s.dataDir), "s2.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s.inner.recv = bus.ReceiveResult{Messages: []bus.Message{s.human(t, 1, s.nowMs), agentMsg(2, nil)}, Batch: "t1"}
	r, err := s.l.Receive(context.Background(), bus.ReceiveInput{Session: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	wantSeqs(t, "delivered", r.Messages, 2)
	wantDropped(t, r, "no_session_state")
	if after, rerr := os.ReadFile(path); rerr != nil || string(before) != string(after) {
		t.Fatal("the file was written")
	}
}

// TestEmptyReceiveCarriesNoDropped: a receive with no messages reports no
// drops, whatever the layer below left in the result.
func TestEmptyReceiveCarriesNoDropped(t *testing.T) {
	s := newSessEnv(t, 0)
	s.inner.recv = bus.ReceiveResult{Dropped: []bus.Dropped{{Channel: "ops", Seq: 9, Reason: "postdated"}}}
	r, err := s.l.Receive(context.Background(), bus.ReceiveInput{Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Messages) != 0 || len(r.Dropped) != 0 {
		t.Fatalf("messages %d, dropped %v", len(r.Messages), r.Dropped)
	}
}
