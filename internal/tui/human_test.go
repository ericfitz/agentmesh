package tui

import (
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/bus"
)

func humanMsg(ch string, id, seq int64, src, email string) bus.Message {
	return bus.Message{
		Seq: seq, Channel: ch, ChannelID: id, Sender: email, SenderKind: bus.IdentityHuman, CreatedAt: 1,
		Content: "signed hello", Origin: &bus.Origin{Source: src, Email: email},
	}
}

func TestHumanLabel(t *testing.T) {
	cases := []struct {
		name string
		m    bus.Message
		want string
	}{
		{"api", humanMsg("dev", 1, 1, "api", "dana@example.com"), "dana@example.com"},
		{"slack", humanMsg("dev", 1, 1, "slack", "dana@example.com"), "dana@example.com via Slack"},
		{"agent", bus.Message{Sender: "sam"}, ""},
		{"no email", bus.Message{Origin: &bus.Origin{Source: "api"}}, ""},
	}
	for _, c := range cases {
		if got := humanLabel(c.m); got != c.want {
			t.Errorf("%s: humanLabel = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestHumanEmailShownInStreamAndSearch(t *testing.T) {
	f := newFixture(t)
	f.samSend("dev", "hello")
	f.receive(t)
	f.m.addMessages("dev", []bus.Message{humanMsg("dev", 0, 50, "slack", "dana@example.com")})
	f.m.refreshStream()
	if s := f.stream(); !strings.Contains(s, "dana@example.com via Slack") {
		t.Fatalf("stream lacks the signed email:\n%s", s)
	}
	f.m.search.hits = []bus.SearchHit{{Message: humanMsg("dev", 0, 50, "api", "dana@example.com")}}
	f.m.search.ran = true
	f.m.mode = modeSearch
	if v := stripANSI(f.m.viewSearch()); !strings.Contains(v, "dana@example.com") {
		t.Fatalf("search lacks the signed email:\n%s", v)
	}
}

func TestDroppedPlaceholder(t *testing.T) {
	f := newFixture(t)
	f.samSend("dev", "hello")
	f.receive(t)
	f.m.addMessages("dev", []bus.Message{{Seq: 60, Channel: "dev", Dropped: "signature_invalid"}})
	f.m.refreshStream()
	s := f.stream()
	want := "human message not delivered: signature_invalid (seq 60)"
	if !strings.Contains(s, want) {
		t.Fatalf("stream lacks %q:\n%s", want, s)
	}
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, "not delivered") && (strings.Contains(l, "sam") || strings.Contains(l, "(today)")) {
			t.Fatalf("placeholder row carries a sender or a time: %q", l)
		}
	}
	f.m.search.hits = []bus.SearchHit{{Message: bus.Message{Seq: 61, Channel: "dev", Dropped: "channel_mismatch"}}}
	f.m.search.ran = true
	f.m.mode = modeSearch
	if v := stripANSI(f.m.viewSearch()); !strings.Contains(v, "human message not delivered: channel_mismatch (seq 61)") {
		t.Fatalf("search lacks the placeholder:\n%s", v)
	}
}

func TestRenamedHumanMessageStaysInItsPane(t *testing.T) {
	f := newFixture(t)
	// A message read normally teaches the id of dev.
	m1 := humanMsg("dev", 7, 70, "api", "dana@example.com")
	_, _ = f.m.Update(batchMsg{res: bus.ReceiveResult{Messages: []bus.Message{m1}}})
	// After a rename, a message signed under the old name carries id 7.
	old := humanMsg("old-name", 7, 71, "api", "dana@example.com")
	old.Renamed = true
	_, _ = f.m.Update(batchMsg{res: bus.ReceiveResult{Messages: []bus.Message{old}}})
	got := false
	for _, x := range f.m.msgs["dev"] {
		if x.Seq == 71 && x.Channel == "dev" {
			got = true
		}
	}
	if !got {
		t.Fatalf("renamed message not filed under dev: %v", f.m.msgs["dev"])
	}
	if _, ok := f.m.msgs["old-name"]; ok {
		t.Fatal("a pane was opened for the old name")
	}
	// A channel read nothing of keeps the signed name.
	other := humanMsg("elsewhere", 99, 5, "api", "dana@example.com")
	other.Renamed = true
	_, _ = f.m.Update(batchMsg{res: bus.ReceiveResult{Messages: []bus.Message{other}}})
	if len(f.m.msgs["elsewhere"]) != 1 {
		t.Fatalf("unknown id should fall back to the signed name: %v", f.m.msgs)
	}
}

func TestStatusLineRoot(t *testing.T) {
	f := newFixture(t)
	f.m.width = 160
	if v := stripANSI(f.m.renderStatusBar()); strings.Contains(v, "root ") {
		t.Fatalf("unset root shown: %q", v)
	}
	f.m.host.RootThumbprint = "abcdefghijklmnopqrstuvwxyz"
	v := stripANSI(f.m.renderStatusBar())
	if !strings.Contains(v, "root abcdefghijkl") || strings.Contains(v, "abcdefghijklm") {
		t.Fatalf("status line = %q", v)
	}
}
