package bus

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestSplitDropped(t *testing.T) {
	in := []Message{
		{Seq: 1, Channel: "a"},
		{Seq: 2, Channel: "a", Dropped: "bad_signature"},
		{Seq: 3, Channel: "b"},
		{Seq: 4, Channel: "b", Dropped: "untrusted_chain"},
	}
	kept, dropped := SplitDropped(in)
	if want := []Message{{Seq: 1, Channel: "a"}, {Seq: 3, Channel: "b"}}; !reflect.DeepEqual(kept, want) {
		t.Errorf("kept = %+v, want %+v", kept, want)
	}
	if want := []Dropped{{Channel: "a", Seq: 2, Reason: "bad_signature"}, {Channel: "b", Seq: 4, Reason: "untrusted_chain"}}; !reflect.DeepEqual(dropped, want) {
		t.Errorf("dropped = %+v, want %+v", dropped, want)
	}

	kept, dropped = SplitDropped(nil)
	if kept == nil || dropped == nil || len(kept) != 0 || len(dropped) != 0 {
		t.Errorf("nil in: kept = %#v, dropped = %#v; want two empty non-nil slices", kept, dropped)
	}
}

func TestSplitDroppedHits(t *testing.T) {
	in := []SearchHit{
		{Message: Message{Seq: 1, Channel: "a"}, Score: 1},
		{Message: Message{Seq: 2, Channel: "b", Dropped: "bad_signature"}},
		{Message: Message{Seq: 3, Channel: "a"}, Score: 2},
	}
	kept, dropped := SplitDroppedHits(in)
	if len(kept) != 2 || kept[0].Seq != 1 || kept[1].Seq != 3 || len(dropped) != 1 || dropped[0] != (Dropped{Channel: "b", Seq: 2, Reason: "bad_signature"}) {
		t.Fatalf("kept %+v dropped %+v", kept, dropped)
	}
	kept, dropped = SplitDroppedHits(nil)
	if kept == nil || dropped == nil || len(kept) != 0 || len(dropped) != 0 {
		t.Fatalf("nil input: %#v %#v", kept, dropped)
	}
}

// DeliveredChannel is client-only: it never appears in marshaled output, so
// the signed payload and the wire cannot carry it.
func TestDeliveredChannelIsNotMarshaled(t *testing.T) {
	b, err := json.Marshal(Message{Channel: "a", DeliveredChannel: "secret-delivered"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "secret-delivered") || strings.Contains(strings.ToLower(string(b)), "deliveredchannel") {
		t.Fatalf("DeliveredChannel is in the JSON: %s", b)
	}
}
