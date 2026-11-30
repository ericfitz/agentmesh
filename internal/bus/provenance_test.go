package bus

import (
	"reflect"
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
