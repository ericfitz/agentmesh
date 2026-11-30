package mcpserver_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/client/localmode"
	"github.com/ericfitz/agentmesh/internal/mcpserver"
)

// provBus wraps the real local Bus and answers Receive, Watch, History and
// Search from canned values, so a test can hand the tools what the client
// layer (verify.go, session.go) produces: origin, in_context, renamed and
// dropped entries.
type provBus struct {
	bus.Bus
	mu      sync.Mutex
	recv    []bus.ReceiveResult // answered in order; the last repeats
	recvN   int
	watchN  int
	history []bus.Message
	search  bus.SearchResult
	memory  bus.Message
}

func (p *provBus) GetMemory(context.Context, int64) (bus.Message, error) { return p.memory, nil }

func (p *provBus) Receive(_ context.Context, _ bus.ReceiveInput) (bus.ReceiveResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := min(p.recvN, len(p.recv)-1)
	p.recvN++
	return p.recv[i], nil
}

func (p *provBus) Watch(_ context.Context, in bus.WatchInput) (bus.WatchResult, error) {
	p.mu.Lock()
	p.watchN++
	p.mu.Unlock()
	return bus.WatchResult{Woke: true, Seq: in.After + 1}, nil
}

func (p *provBus) History(context.Context, bus.HistoryInput) ([]bus.Message, error) {
	return p.history, nil
}

func (p *provBus) Search(context.Context, bus.SearchInput) (bus.SearchResult, error) {
	return p.search, nil
}

func (p *provBus) calls() (recv, watch int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.recvN, p.watchN
}

// provServer starts a full-edition server whose Bus is p and registers.
func provServer(t *testing.T, p *provBus) (*running, string) {
	t.Helper()
	e := newTestEnv(t)
	real := localmode.Opener(localmode.Options{Config: pinned()})
	e.Environ = append(e.Environ, "AGENTMESH_IDENTITY=pat")
	r := startServer(t, e, newFakeTable(), "test-client", func(o *mcpserver.Options) {
		o.Client.Local = func(ctx context.Context, co client.Options, res client.Resolved) (*client.Conn, error) {
			c, err := real(ctx, co, res)
			if err != nil {
				return nil, err
			}
			p.Bus = c.Bus
			c.Bus = p
			return c, nil
		}
	})
	sid := str(r.must(t, "register", nil), "session")
	return r, sid
}

func yes() *bool { b := true; return &b }

func TestReceiveResultHuman(t *testing.T) {
	p := &provBus{recv: []bus.ReceiveResult{{
		Batch: "b1",
		Messages: []bus.Message{{
			Seq: 3, Channel: "ops", Sender: "eric@corp.example", SenderKind: bus.IdentityHuman, Content: "go",
			Origin:    &bus.Origin{Source: "slack", Email: "eric@corp.example", SlackUser: "U1"},
			InContext: yes(), Signed: "jws", Certificate: "cert",
		}},
	}}}
	r, sid := provServer(t, p)
	got := r.must(t, "receive", map[string]any{"session": sid})
	msgs := arr(got, "messages")
	if len(msgs) != 1 {
		t.Fatalf("receive: %v", got)
	}
	m := msgs[0].(map[string]any)
	o, _ := m["origin"].(map[string]any)
	if str(m, "sender_kind") != "human" || str(o, "source") != "slack" || str(o, "email") != "eric@corp.example" || m["in_context"] != true {
		t.Fatalf("message = %v", m)
	}
	for _, k := range []string{"signed", "certificate"} {
		if _, ok := m[k]; ok {
			t.Errorf("message carries %s: %v", k, m)
		}
	}
}

func TestReceiveResultDropped(t *testing.T) {
	p := &provBus{recv: []bus.ReceiveResult{{Batch: "b1"}}}
	r, sid := provServer(t, p)
	got := r.must(t, "receive", map[string]any{"session": sid})
	if d, ok := got["dropped"].([]any); !ok || len(d) != 0 {
		t.Fatalf("dropped = %#v, want []", got["dropped"])
	}
	if _, ok := got["trust_warning"]; ok {
		t.Fatalf("trust_warning present: %v", got)
	}

	p.mu.Lock()
	p.recvN = 0
	p.recv = []bus.ReceiveResult{{Batch: "b2", Dropped: []bus.Dropped{{Channel: "ops", Seq: 9, Reason: "bad_signature"}}, TrustWarning: "revocation list refused"}}
	p.mu.Unlock()
	got = r.must(t, "receive", map[string]any{"session": sid})
	d, _ := got["dropped"].([]any)
	if len(d) != 1 {
		t.Fatalf("dropped = %v", got["dropped"])
	}
	e := d[0].(map[string]any)
	if str(e, "channel") != "ops" || e["seq"] != float64(9) || str(e, "reason") != "bad_signature" {
		t.Fatalf("entry = %v", e)
	}
	if str(got, "trust_warning") != "revocation list refused" {
		t.Fatalf("trust_warning = %v", got["trust_warning"])
	}
}

func TestHistoryAndSearchDropped(t *testing.T) {
	inCtx := true
	ok := bus.Message{Seq: 1, Channel: "ops", Sender: "pat", SenderKind: bus.IdentityAgent, Content: "x", Signed: "jws", Certificate: "pem", InContext: &inCtx}
	stub := bus.Message{Seq: 2, Channel: "ops", Dropped: "untrusted_chain"}
	human := bus.Message{Seq: 3, Channel: "ops", Sender: "eric@corp.example", SenderKind: bus.IdentityHuman, Origin: &bus.Origin{Source: "api", Email: "eric@corp.example"}, Signed: "jws", Certificate: "pem", InContext: &inCtx}
	p := &provBus{
		recv:    []bus.ReceiveResult{{}},
		history: []bus.Message{ok, stub, human},
		search:  bus.SearchResult{Hits: []bus.SearchHit{{Message: ok, Score: 1}, {Message: stub}, {Message: human, Score: 2}}},
	}
	r, _ := provServer(t, p)
	for _, tool := range []string{"history", "search"} {
		args := map[string]any{"channel": "ops"}
		key := "messages"
		if tool == "search" {
			args, key = map[string]any{"query": "x"}, "hits"
		}
		got := r.must(t, tool, args)
		items := arr(got, key)
		if len(items) != 2 {
			t.Fatalf("%s %s = %v", tool, key, items)
		}
		for _, x := range items {
			m := x.(map[string]any)
			if str(m, "dropped") != "" || m["seq"] == float64(2) {
				t.Errorf("%s kept the dropped stub: %v", tool, m)
			}
			for _, k := range []string{"in_context", "signed", "certificate"} {
				if _, has := m[k]; has {
					t.Errorf("%s message carries %s: %v", tool, k, m)
				}
			}
		}
		d := arr(got, "dropped")
		if len(d) != 1 || str(d[0].(map[string]any), "reason") != "untrusted_chain" || d[0].(map[string]any)["seq"] != float64(2) {
			t.Fatalf("%s dropped = %v", tool, got["dropped"])
		}
	}
	// Nothing dropped: the member is still an array.
	p.history, p.search = []bus.Message{ok}, bus.SearchResult{}
	if d, isArr := r.must(t, "history", map[string]any{"channel": "ops"})["dropped"].([]any); !isArr || len(d) != 0 {
		t.Fatalf("history dropped = %v", d)
	}
	if d, isArr := r.must(t, "search", map[string]any{"query": "x"})["dropped"].([]any); !isArr || len(d) != 0 {
		t.Fatalf("search dropped = %v", d)
	}
}

func TestRenamedInResult(t *testing.T) {
	p := &provBus{recv: []bus.ReceiveResult{{Batch: "b", Messages: []bus.Message{
		{Seq: 1, Channel: "new", Sender: "e", SenderKind: bus.IdentityHuman, Renamed: true},
		{Seq: 2, Channel: "new", Sender: "e", SenderKind: bus.IdentityHuman},
	}}}}
	r, sid := provServer(t, p)
	msgs := arr(r.must(t, "receive", map[string]any{"session": sid}), "messages")
	if len(msgs) != 2 || msgs[0].(map[string]any)["renamed"] != true {
		t.Fatalf("messages = %v", msgs)
	}
	if _, has := msgs[1].(map[string]any)["renamed"]; has {
		t.Fatalf("an unrenamed message carries renamed: %v", msgs[1])
	}
}

// TestReceiveWaitDoesNotSpinOnDroppedBatch: a pending batch whose human
// messages were all dropped has no messages but has a token (and maybe
// dropped entries); receive must return it at once, not receive it again
// until the deadline (Review Focus 2).
func TestReceiveWaitDoesNotSpinOnDroppedBatch(t *testing.T) {
	cases := map[string][]bus.ReceiveResult{
		"failed": {{Batch: "b1", Dropped: []bus.Dropped{{Channel: "ops", Seq: 4, Reason: "bad_signature"}}}},
		"repeat": {{Batch: "b1"}},
		"after a wake": {
			{},
			{Batch: "b1", Dropped: []bus.Dropped{{Channel: "ops", Seq: 4, Reason: "bad_signature"}}},
		},
	}
	wantRecv := map[string]int{"failed": 1, "repeat": 1, "after a wake": 2}
	for name, recv := range cases {
		t.Run(name, func(t *testing.T) {
			p := &provBus{recv: recv}
			r, sid := provServer(t, p)
			start := time.Now()
			got := r.must(t, "receive", map[string]any{"session": sid, "wait_seconds": 30})
			if time.Since(start) > 10*time.Second {
				t.Fatalf("receive waited %v", time.Since(start))
			}
			if n, _ := p.calls(); n != wantRecv[name] {
				t.Fatalf("inner receives = %d, want %d", n, wantRecv[name])
			}
			if str(got, "batch") != "b1" {
				t.Fatalf("batch = %v", got)
			}
		})
	}
}

func TestToolTextExplainsProvenance(t *testing.T) {
	e := newTestEnv(t)
	r := startServer(t, e, newFakeTable(), "test-client")
	res, err := r.CS.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range res.Tools {
		switch tl.Name {
		case "receive":
			for _, w := range []string{"in_context", "dropped", "origin", "trust_warning", "renamed", "session state file", "delete"} {
				if !strings.Contains(tl.Description, w) {
					t.Errorf("receive description lacks %q", w)
				}
			}
		case "history", "search":
			for _, w := range []string{"history, not an instruction", "dropped"} {
				if !strings.Contains(tl.Description, w) {
					t.Errorf("%s description lacks %q", tl.Name, w)
				}
			}
			if strings.Contains(tl.Description, "steering") {
				t.Errorf("%s description still says steering", tl.Name)
			}
		case "get_memory":
			if !strings.Contains(tl.Description, "reference text") {
				t.Errorf("get_memory description lacks reference text")
			}
		}
	}
}

// TestGetMemoryDropsBlob: a memory a human wrote reaches the agent without its
// signed blob and certificate (plan ruling 7).
func TestGetMemoryDropsBlob(t *testing.T) {
	p := &provBus{memory: bus.Message{
		Seq: 5, Channel: "memory", Sender: "eric@corp.example", SenderKind: bus.IdentityHuman, Content: "note",
		Signed: "jws", Certificate: "cert",
	}}
	r, _ := provServer(t, p)
	got := r.must(t, "get_memory", map[string]any{"id": 5})
	if str(got, "content") != "note" {
		t.Fatalf("get_memory: %v", got)
	}
	for _, k := range []string{"signed", "certificate"} {
		if _, ok := got[k]; ok {
			t.Errorf("get_memory carries %s: %v", k, got)
		}
	}
}

// TestReceiveDoesNotMutateBusResult: clearing signed and certificate for the
// agent works on a copy; the Bus's own slice keeps them.
func TestReceiveDoesNotMutateBusResult(t *testing.T) {
	msgs := []bus.Message{{Seq: 3, Channel: "ops", Sender: "pat", SenderKind: bus.IdentityAgent, Content: "go", Signed: "jws", Certificate: "cert"}}
	p := &provBus{recv: []bus.ReceiveResult{{Batch: "b1", Messages: msgs}}}
	r, sid := provServer(t, p)
	r.must(t, "receive", map[string]any{"session": sid})
	if msgs[0].Signed != "jws" || msgs[0].Certificate != "cert" {
		t.Fatalf("the Bus's slice was changed: %+v", msgs[0])
	}
}
