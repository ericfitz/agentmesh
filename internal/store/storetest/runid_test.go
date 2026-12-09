package storetest

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestRunID(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 10, 11, 12, 500, time.UTC)
	id := NewRunID(t0)
	if !regexp.MustCompile(`^r[0-9a-z]{11}$`).MatchString(id) {
		t.Fatalf("run id %q does not match ^r[0-9a-z]{11}$", id)
	}
	if a, b := NewRunID(t0), NewRunID(t0); a == id && b == id {
		t.Error("three run ids of the same second are equal: no random part")
	}
	gotID, suffix, created, ok := ParseRunName("amtest_" + id + "_o")
	if !ok || gotID != id || suffix != "o" || !created.Equal(t0.Truncate(time.Second)) {
		t.Errorf("ParseRunName = %q %q %v %v", gotID, suffix, created, ok)
	}
	for _, s := range []string{"u", "g", "a1o", "a99o"} {
		if _, got, _, ok := ParseRunName("amtest_" + id + "_" + s); !ok || got != s {
			t.Errorf("suffix %q refused", s)
		}
	}
	refused := []string{
		"amtest_admin",
		"AMTEST_" + strings.ToUpper(id) + "_O",
		"amtest_" + id + "_abcdef",
		"other_" + id + "_o",
		"amtest_" + id,
		"amtest_" + id + "_",
	}
	for _, s := range []string{"a0o", "a01o", "a100o", "ao", "x"} {
		refused = append(refused, "amtest_"+id+"_"+s)
	}
	for _, n := range refused {
		if _, _, _, ok := ParseRunName(n); ok {
			t.Errorf("ParseRunName(%q) accepted", n)
		}
	}
	if len("amtest_"+id+"_a99o") > 30 {
		t.Error("the longest run name exceeds 30 bytes")
	}
}
