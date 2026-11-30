package tui

import (
	"context"
	"slices"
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
	rows := 0
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, "not delivered") {
			rows++
			if got := strings.TrimSpace(stripANSI(l)); got != want {
				t.Fatalf("placeholder row is %q, want exactly %q (no sender, no time)", got, want)
			}
		}
	}
	if rows != 1 {
		t.Fatalf("%d placeholder rows, want 1:\n%s", rows, s)
	}
	f.m.search.hits = []bus.SearchHit{{Message: bus.Message{Seq: 61, Channel: "dev", Dropped: "channel_mismatch"}}}
	f.m.search.ran = true
	f.m.mode = modeSearch
	if v := stripANSI(f.m.viewSearch()); !strings.Contains(v, droppedLine(61, "channel_mismatch")) {
		t.Fatalf("search lacks the placeholder:\n%s", v)
	}
}

// A search hit for a renamed human message shows the channel its id names now,
// as the message view does, not the name it was signed under.
func TestSearchRowShowsCurrentChannelName(t *testing.T) {
	f := newFixture(t)
	f.samSend("dev", "hello")
	f.receive(t)
	_, _ = f.m.Update(batchMsg{res: bus.ReceiveResult{Messages: []bus.Message{humanMsg("dev", 7, 70, "api", "dana@example.com")}}})
	old := humanMsg("old-name", 7, 71, "api", "dana@example.com")
	old.Renamed = true
	f.m.search.hits = []bus.SearchHit{{Message: old}}
	f.m.search.ran = true
	f.m.mode = modeSearch
	v := stripANSI(f.m.viewSearch())
	if !strings.Contains(v, "dev #71") || strings.Contains(v, "old-name") {
		t.Fatalf("search row does not show the current channel name:\n%s", v)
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
}

// pagedBus answers History from canned pages, whatever the core holds.
type pagedBus struct {
	bus.Bus
	pages map[string][]bus.Message
}

func (p pagedBus) History(ctx context.Context, in bus.HistoryInput) ([]bus.Message, error) {
	if ms, ok := p.pages[in.Channel]; ok {
		return ms, nil
	}
	return p.Bus.History(ctx, in)
}

// A renamed message whose id nothing has named yet is parked, not filed under
// the signed name (no rail row has it); one history page of the channels with
// an unknown id teaches the id and releases it (plan ruling 16).
func TestRenamedUnknownIDParkedThenFiled(t *testing.T) {
	pages := map[string][]bus.Message{"fresh": {humanMsg("fresh", 9, 60, "api", "dana@example.com")}}
	f := newFixtureWith(t, func(b bus.Bus) bus.Bus { return pagedBus{Bus: b, pages: pages} }, Host{})
	f.setRailChannels(bus.Channel{Name: "dev", Kind: bus.KindOrdinary}, bus.Channel{Name: "fresh", Kind: bus.KindOrdinary})
	old := humanMsg("old-fresh", 9, 81, "api", "dana@example.com")
	old.Renamed = true
	f.send(batchMsg{res: bus.ReceiveResult{Messages: []bus.Message{old}}})
	if _, ok := f.m.msgs["old-fresh"]; ok {
		t.Fatal("a pane was opened for the signed name")
	}
	var got []int64
	for _, x := range f.m.msgs["fresh"] {
		if x.Channel != "fresh" {
			t.Errorf("released message is in channel %q", x.Channel)
		}
		got = append(got, x.Seq)
	}
	if !slices.Equal(got, []int64{81}) {
		t.Fatalf("fresh holds seqs %v, want only the released 81 (the probe page itself is not added)", got)
	}
	if len(f.m.unfiled) != 0 {
		t.Fatalf("still parked: %v", f.m.unfiled)
	}
}

// A mapping learned before a rename is not used after the list changes.
func TestChannelIDsPrunedOnSetChannels(t *testing.T) {
	f := newFixture(t)
	f.m.chanIDs[7], f.m.chanIDs[8] = "dev", "gone"
	f.setRailChannels(bus.Channel{Name: "dev", Kind: bus.KindOrdinary})
	if _, ok := f.m.chanIDs[8]; ok {
		t.Fatal("the id of a channel the list no longer has was kept")
	}
	if f.m.chanIDs[7] != "dev" {
		t.Fatal("the id of a listed channel was dropped")
	}
}

func TestReplyToPlaceholderRefused(t *testing.T) {
	f := newFixture(t)
	ch := f.m.selName()
	f.m.addMessages(ch, []bus.Message{{Seq: 90, Channel: ch, Dropped: "signature_invalid"}})
	f.m.refreshStream()
	f.m.mode = modeNormal
	f.m.replyTo = nil
	rs := f.m.rows(ch)
	f.m.cursor = slices.IndexFunc(rs, func(r row) bool { return r.msg.Seq == 90 })
	if f.m.cursor < 0 {
		t.Fatal("no placeholder row")
	}
	f.key("r")
	if f.m.replyTo != nil || f.m.mode != modeNormal {
		t.Fatalf("replyTo %v, mode %v: a placeholder was made the target", f.m.replyTo, f.m.mode)
	}
}

func TestAddMessagesPrefersVerified(t *testing.T) {
	ph := bus.Message{Seq: 5, Channel: "dev", Dropped: "unknown_certificate"}
	ok := humanMsg("dev", 1, 5, "api", "dana@example.com")
	for name, in := range map[string][]bus.Message{"placeholder first": {ph, ok}, "verified first": {ok, ph}} {
		f := newFixture(t)
		f.m.addMessages("dev", in)
		var seq5 []bus.Message
		for _, x := range f.m.msgs["dev"] {
			if x.Seq == 5 {
				seq5 = append(seq5, x)
			}
		}
		if len(seq5) != 1 || seq5[0].Dropped != "" {
			t.Errorf("%s: seq 5 rows %+v, want the verified one", name, seq5)
		}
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
