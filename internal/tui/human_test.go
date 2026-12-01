package tui

import (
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

// renamedMsg is a verified human message signed under old and delivered under
// delivered (Option A, Eric 2026-11-30: the client sets DeliveredChannel).
func renamedMsg(old, delivered string, id, seq int64) bus.Message {
	x := humanMsg(old, id, seq, "api", "dana@example.com")
	x.Renamed = true
	x.DeliveredChannel = delivered
	return x
}

// A renamed message is filed under the channel it was delivered on, with no
// channel id learned first and no history read, and no pane opens for the
// signed name.
func TestRenamedFiledUnderDeliveredChannel(t *testing.T) {
	f := newFixture(t)
	f.setRailChannels(bus.Channel{Name: "fresh", Kind: bus.KindOrdinary})
	f.send(batchMsg{res: bus.ReceiveResult{
		Messages: []bus.Message{renamedMsg("old-fresh", "fresh", 9, 81)},
		// A dropped placeholder alone teaches no channel id; it must not matter.
		Dropped: []bus.Dropped{{Channel: "fresh", Seq: 82, Reason: "signature_invalid"}},
	}})
	if _, ok := f.m.msgs["old-fresh"]; ok {
		t.Fatal("a pane was opened for the signed name")
	}
	var got []int64
	for _, x := range f.m.msgs["fresh"] {
		got = append(got, x.Seq)
	}
	slices.Sort(got)
	if !slices.Equal(got, []int64{81, 82}) {
		t.Fatalf("fresh holds seqs %v, want 81 and 82", got)
	}
}

// The signed name is itself a live rail channel (signed "ops", delivered on
// "ops2", both on the rail): the message files under the delivered channel
// only, never under the channel its signed payload names.
func TestRenamedSignedNameThatIsALiveChannel(t *testing.T) {
	f := newFixture(t)
	f.setRailChannels(bus.Channel{Name: "ops", Kind: bus.KindOrdinary}, bus.Channel{Name: "ops2", Kind: bus.KindOrdinary})
	f.send(batchMsg{res: bus.ReceiveResult{Messages: []bus.Message{renamedMsg("ops", "ops2", 11, 90)}}})
	if n := len(f.m.msgs["ops"]); n != 0 {
		t.Fatalf("the signed channel ops holds %d message(s), want none", n)
	}
	if len(f.m.msgs["ops2"]) != 1 || f.m.msgs["ops2"][0].Seq != 90 {
		t.Fatalf("ops2 holds %v", f.m.msgs["ops2"])
	}
}

// A tasks channel does not load through history, so only the delivered name
// can file a renamed message there.
func TestRenamedFiledUnderTasksChannel(t *testing.T) {
	f := newFixture(t)
	f.setRailChannels(bus.Channel{Name: "work", Kind: bus.KindTasks})
	f.send(batchMsg{res: bus.ReceiveResult{Messages: []bus.Message{renamedMsg("old-work", "work", 5, 40)}}})
	if _, ok := f.m.msgs["old-work"]; ok {
		t.Fatal("a pane was opened for the signed name")
	}
	if len(f.m.msgs["work"]) != 1 || f.m.msgs["work"][0].Channel != "work" {
		t.Fatalf("work holds %v", f.m.msgs["work"])
	}
}

// A search hit for a renamed message shows the delivered channel name.
func TestSearchRowShowsDeliveredChannelName(t *testing.T) {
	f := newFixture(t)
	f.setRailChannels(bus.Channel{Name: "dev", Kind: bus.KindOrdinary})
	f.m.search.hits = []bus.SearchHit{{Message: renamedMsg("old-name", "dev", 7, 71)}}
	f.m.search.ran = true
	f.m.mode = modeSearch
	v := stripANSI(f.m.viewSearch())
	if !strings.Contains(v, "dev #71") || strings.Contains(v, "old-name") {
		t.Fatalf("search row does not show the delivered channel name:\n%s", v)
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
