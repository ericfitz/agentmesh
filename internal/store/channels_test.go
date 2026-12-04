package store

import "testing"

func TestValidKind(t *testing.T) {
	for _, k := range []Kind{KindOrdinary, KindMemory, KindTasks} {
		if !ValidKind(k) {
			t.Errorf("ValidKind(%q) = false, want true", k)
		}
	}
	for _, k := range []Kind{"", "dm", "Ordinary"} {
		if ValidKind(k) {
			t.Errorf("ValidKind(%q) = true, want false", k)
		}
	}
}
