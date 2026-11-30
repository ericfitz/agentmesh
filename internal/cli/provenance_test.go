package cli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/pki"
	"github.com/ericfitz/agentmesh/internal/provenance"
	"github.com/ericfitz/agentmesh/internal/sessionstate"
	"github.com/ericfitz/agentmesh/internal/trust"
	"github.com/ericfitz/agentmesh/internal/trusttest"
)

const provServer = "http://127.0.0.1:1"

// humanSecret is the content of every human message these tests sign; a
// dropped one must never reach standard output.
const humanSecret = "signed secret text"

// signer is a trust store holding a pinned root and intermediate, and a leaf
// that signs human messages.
type signer struct {
	store trust.Store
	leaf  *x509.Certificate
	key   ed25519.PrivateKey
	now   time.Time
}

func newSigner(t *testing.T) *signer {
	t.Helper()
	now := time.Now().Truncate(time.Millisecond)
	f := trusttest.New(t, now)
	raw, err := os.ReadFile(f.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(raw)
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := pki.IssueLeaf(f.Intermediate, k.(*ecdsa.PrivateKey), pub, now.Add(-time.Hour), 6*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	st := trust.Store{Dir: t.TempDir() + "/trust"}
	b := trust.Bundle{TrustNumber: 1, Root: f.Root.Raw, Installation: f.Installation, Intermediates: [][]byte{f.Intermediate.Raw}}
	if _, err := st.Accept(b, trust.Expect{Server: provServer}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Apply(b); err != nil {
		t.Fatal(err)
	}
	return &signer{store: st, leaf: leaf, key: priv, now: now}
}

// human is a delivered human message; tamper breaks its signature.
func (s *signer) human(t *testing.T, seq int64, tamper bool) bus.Message {
	t.Helper()
	p := provenance.Payload{
		V: 1, Seq: seq, ChannelID: 3, Channel: "ops", Sender: "dana@example.com", SenderKind: provenance.Human,
		Display: "Dana", TS: s.now.UnixMilli(), Content: humanSecret,
		Origin: provenance.Origin{Source: provenance.SourceAPI, Email: "dana@example.com"},
	}
	signed, err := provenance.Sign(p, s.leaf, s.key)
	if err != nil {
		t.Fatal(err)
	}
	if tamper {
		signed = signed[:len(signed)-4] + "AAAA"
	}
	return bus.Message{
		Seq: seq, Channel: "ops", Sender: "someone", SenderKind: bus.IdentityHuman, CreatedAt: 1, Content: "plain",
		ChannelID: 3, Signed: signed, Certificate: base64.StdEncoding.EncodeToString(s.leaf.Raw),
	}
}

// answerBus answers canned results under the real trust layer, as a server
// would, and records every Receive input.
type answerBus struct {
	bus.Bus
	mu     sync.Mutex
	recv   bus.ReceiveResult
	hist   []bus.Message
	search bus.SearchResult
	ins    []bus.ReceiveInput
}

func (a *answerBus) Receive(_ context.Context, in bus.ReceiveInput) (bus.ReceiveResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ins = append(a.ins, in)
	return a.recv, nil
}
func (a *answerBus) History(context.Context, bus.HistoryInput) ([]bus.Message, error) {
	return append([]bus.Message(nil), a.hist...), nil
}
func (a *answerBus) Search(context.Context, bus.SearchInput) (bus.SearchResult, error) {
	return a.search, nil
}

// withLayer puts the trust layer over an answerBus on every Conn the commands
// open.
func withLayer(t *testing.T, e *testEnv, s *signer) *answerBus {
	t.Helper()
	a := &answerBus{}
	testConn = func(c *client.Conn) {
		a.Bus = c.Bus
		c.Bus = client.NewLayer(a, client.LayerOptions{
			Store: s.store, DataDir: e.DataDir, Profile: "default", Identity: "pat", SessionRules: true,
			Expect: trust.Expect{Server: provServer},
		})
	}
	t.Cleanup(func() { testConn = nil })
	return a
}

func runCmd(t *testing.T, e *testEnv, f opRunFunc, args ...string) (int, string, string) {
	t.Helper()
	var o, er bytes.Buffer
	code := f(context.Background(), args, e.Environ, strings.NewReader(""), &o, &er)
	return code, o.String(), er.String()
}

// members decodes a JSON object into its raw members.
func members(t *testing.T, out string) map[string]string {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatalf("not a JSON object: %q: %v", out, err)
	}
	m := map[string]string{}
	for k, v := range raw {
		m[k] = strings.Join(strings.Fields(string(v)), "")
	}
	return m
}

func TestHistoryPrintsObject(t *testing.T) {
	e := newTestEnv(t)
	if code, _, er := runCmd(t, e, RunSend, "general", "hi"); code != 0 {
		t.Fatalf("send: %d %s", code, er)
	}
	code, out, er := runCmd(t, e, RunHistory, "general")
	if code != 0 {
		t.Fatalf("history: %d %s", code, er)
	}
	var r struct {
		Messages []struct{ Content string }
		Dropped  *[]bus.Dropped
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil || len(r.Messages) != 1 || r.Messages[0].Content != "hi" {
		t.Fatalf("history output %q: %v", out, err)
	}
	if r.Dropped == nil || len(*r.Dropped) != 0 || members(t, out)["dropped"] != "[]" {
		t.Fatalf("dropped must be an empty array: %q", out)
	}
	// An empty channel prints empty arrays, never null.
	_, out, _ = runCmd(t, e, RunHistory, "-after", "99", "general")
	if m := members(t, out); m["messages"] != "[]" || m["dropped"] != "[]" {
		t.Fatalf("empty history: %q", out)
	}
}

func TestReceivePrintsDropped(t *testing.T) {
	e := newTestEnv(t)
	s := newSigner(t)
	a := withLayer(t, e, s)
	a.recv = bus.ReceiveResult{Batch: "b1", Messages: []bus.Message{s.human(t, 7, true)}}
	code, out, er := runCmd(t, e, RunReceive, "-session", "nosuch")
	if code != 0 {
		t.Fatalf("receive: %d %s", code, er)
	}
	var r struct {
		Messages []bus.Message
		Dropped  []bus.Dropped
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil || len(r.Messages) != 0 || len(r.Dropped) != 1 || r.Dropped[0].Seq != 7 || r.Dropped[0].Channel != "ops" || r.Dropped[0].Reason == "" {
		t.Fatalf("receive output %q: %v", out, err)
	}
	for _, leak := range []string{humanSecret, "plain", "dana@example.com", "Dana", "signed", "certificate"} {
		if strings.Contains(out, leak) {
			t.Fatalf("a dropped message leaked %q: %s", leak, out)
		}
	}
	// With nothing dropped the member is still there, as an empty array.
	a.recv = bus.ReceiveResult{}
	_, out, _ = runCmd(t, e, RunReceive, "-session", "nosuch")
	if members(t, out)["dropped"] != "[]" {
		t.Fatalf("empty receive: %q", out)
	}
}

func TestSearchPrintsDropped(t *testing.T) {
	e := newTestEnv(t)
	s := newSigner(t)
	a := withLayer(t, e, s)
	a.search = bus.SearchResult{Hits: []bus.SearchHit{
		{Message: s.human(t, 7, true), Score: 1},
		{Message: bus.Message{Seq: 8, Channel: "ops", Sender: "bot", SenderKind: bus.IdentityAgent, Content: "agent text"}, Score: 0.5},
	}}
	code, out, er := runCmd(t, e, RunSearch, "text")
	if code != 0 {
		t.Fatalf("search: %d %s", code, er)
	}
	var r struct {
		Hits    []struct{ Seq int64 }
		Dropped []bus.Dropped
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil || len(r.Hits) != 1 || r.Hits[0].Seq != 8 || len(r.Dropped) != 1 || r.Dropped[0].Seq != 7 {
		t.Fatalf("search output %q: %v", out, err)
	}
	if strings.Contains(out, humanSecret) || strings.Contains(out, "plain") {
		t.Fatalf("a dropped hit leaked content: %s", out)
	}
	// The same for history.
	a.hist = []bus.Message{s.human(t, 7, true)}
	_, out, _ = runCmd(t, e, RunHistory, "ops")
	if m := members(t, out); strings.Contains(out, humanSecret) || m["messages"] != "[]" || !strings.Contains(m["dropped"], `"seq":7`) {
		t.Fatalf("history of a tampered row: %s", out)
	}
	a.search = bus.SearchResult{}
	_, out, _ = runCmd(t, e, RunSearch, "text")
	if m := members(t, out); m["hits"] != "[]" || m["dropped"] != "[]" {
		t.Fatalf("empty search: %q", out)
	}
}

func TestThrowawayReceiveDropsHuman(t *testing.T) {
	e := newTestEnv(t)
	s := newSigner(t)
	a := withLayer(t, e, s)
	a.recv = bus.ReceiveResult{Batch: "b1", Messages: []bus.Message{
		s.human(t, 7, false),
		{Seq: 8, Channel: "ops", Sender: "bot", SenderKind: bus.IdentityAgent, Content: "agent text", ChannelID: 3},
	}}
	code, out, er := runCmd(t, e, RunReceive)
	if code != 0 {
		t.Fatalf("receive: %d %s", code, er)
	}
	var r struct {
		Messages []struct{ Seq int64 }
		Dropped  []bus.Dropped
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil || len(r.Messages) != 1 || r.Messages[0].Seq != 8 ||
		len(r.Dropped) != 1 || r.Dropped[0].Reason != "no_session_state" || r.Dropped[0].Seq != 7 {
		t.Fatalf("receive output %q: %v", out, err)
	}
	if strings.Contains(out, humanSecret) {
		t.Fatalf("the human message was printed: %s", out)
	}
	if len(a.ins) != 2 || a.ins[1].Ack != "b1" {
		t.Fatalf("the batch was not acknowledged: %+v", a.ins)
	}
}

func TestReceiveWithSessionFile(t *testing.T) {
	e := newTestEnv(t)
	s := newSigner(t)
	a := withLayer(t, e, s)
	e.writeState(t, sessionstate.File{
		Session: "s1", Identity: "pat", Profile: "default", HarnessPID: 10, HarnessStart: 5, HarnessClient: "claude",
		MCPPID: 42, Primary: true, OpenedAt: s.now.Add(-10 * time.Second).UnixMilli(),
	})
	a.recv = bus.ReceiveResult{Batch: "b1", Messages: []bus.Message{s.human(t, 7, false)}}
	code, out, er := runCmd(t, e, RunReceive, "-session", "s1")
	if code != 0 {
		t.Fatalf("receive: %d %s", code, er)
	}
	var r struct {
		Messages []struct {
			Seq        int64
			Content    string
			SenderKind string `json:"sender_kind"`
			Origin     *bus.Origin
			InContext  *bool `json:"in_context"`
			Signed     string
		}
		Dropped []bus.Dropped
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil || len(r.Messages) != 1 || len(r.Dropped) != 0 {
		t.Fatalf("receive output %q: %v", out, err)
	}
	m := r.Messages[0]
	if m.Content != humanSecret || m.SenderKind != "human" || m.Origin == nil || m.Origin.Email != "dana@example.com" || m.Origin.Source != "api" ||
		m.InContext == nil || !*m.InContext || m.Signed != "" {
		t.Fatalf("message %+v", m)
	}
	for _, leak := range []string{`"signed"`, `"certificate"`} {
		if strings.Contains(out, leak) {
			t.Fatalf("a delivered message carries %s: %s", leak, out)
		}
	}
}

// TestHistoryAndSearchPrintVerifiedHuman: history and search print a verified
// human message from its signed payload (content, origin, sender kind) and
// never the wire members.
func TestHistoryAndSearchPrintVerifiedHuman(t *testing.T) {
	e := newTestEnv(t)
	s := newSigner(t)
	a := withLayer(t, e, s)
	a.hist = []bus.Message{s.human(t, 7, false)}
	a.search = bus.SearchResult{Hits: []bus.SearchHit{{Message: s.human(t, 7, false), Score: 1}}}
	for name, run := range map[string]func() (int, string, string){
		"history": func() (int, string, string) { return runCmd(t, e, RunHistory, "ops") },
		"search":  func() (int, string, string) { return runCmd(t, e, RunSearch, "text") },
	} {
		code, out, er := run()
		if code != 0 {
			t.Fatalf("%s: %d %s", name, code, er)
		}
		var r struct {
			Messages []bus.Message
			Hits     []struct{ bus.Message }
			Dropped  []bus.Dropped
		}
		if err := json.Unmarshal([]byte(out), &r); err != nil || len(r.Dropped) != 0 {
			t.Fatalf("%s output %q: %v", name, out, err)
		}
		ms := r.Messages
		for _, h := range r.Hits {
			ms = append(ms, h.Message)
		}
		if len(ms) != 1 {
			t.Fatalf("%s printed %d messages: %s", name, len(ms), out)
		}
		m := ms[0]
		if m.Content != humanSecret || m.SenderKind != bus.IdentityHuman || m.Origin == nil || m.Origin.Email != "dana@example.com" || m.Origin.Source != "api" {
			t.Errorf("%s message %+v", name, m)
		}
		for _, leak := range []string{`"signed"`, `"certificate"`} {
			if strings.Contains(out, leak) {
				t.Errorf("%s carries %s: %s", name, leak, out)
			}
		}
	}
}

func TestNoUnverifiedFlag(t *testing.T) {
	e := newTestEnv(t)
	for name, f := range map[string]opRunFunc{"receive": RunReceive, "history": RunHistory, "search": RunSearch} {
		args := []string{"-show-unverified", "x"}
		if name == "receive" {
			args = []string{"-show-unverified"}
		}
		code, _, er := runCmd(t, e, f, args...)
		if code != 2 || !strings.Contains(er, "flag provided but not defined: -show-unverified") {
			t.Errorf("%s -show-unverified: exit %d %q, want 2", name, code, er)
		}
	}
	code, _, er := runCmd(t, e, RunTasks, "update", "-replace", "1")
	if code != 2 || !strings.Contains(er, "flag provided but not defined: -replace") {
		t.Errorf("tasks update -replace: exit %d %q, want 2", code, er)
	}
}

func TestReceiveHelpSaysThrowawayShowsNoHuman(t *testing.T) {
	e := newTestEnv(t)
	for _, name := range []string{"receive", "history", "search"} {
		f := map[string]opRunFunc{"receive": RunReceive, "history": RunHistory, "search": RunSearch}[name]
		_, _, er := runCmd(t, e, f, "-h")
		if !strings.Contains(er, "dropped") {
			t.Errorf("%s help does not describe dropped: %s", name, er)
		}
		if name == "receive" && (!strings.Contains(er, "no_session_state") || !strings.Contains(er, "history")) {
			t.Errorf("receive help does not say a throwaway session shows no human message: %s", er)
		}
	}
}
