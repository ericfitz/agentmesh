package atomicfile

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Two Writes to one path at once each use their own temporary name: both
// succeed, the file holds exactly one of the two payloads whole, and no
// temporary file is left.
func TestConcurrentWritesToOnePath(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	payloads := [2]string{strings.Repeat("a", 1<<16), strings.Repeat("b", 1<<16)}
	for round := 0; round < 20; round++ {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range payloads {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = Write(f, []byte(payloads[i]), 0o600)
			}()
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d writer %d: %v", round, i, err)
			}
		}
		if got := readFile(t, f); got != payloads[0] && got != payloads[1] {
			t.Fatalf("round %d: file is neither payload (len %d)", round, len(got))
		}
		if left := temps(t, dir); len(left) != 0 {
			t.Fatalf("round %d: temporary files left: %v", round, left)
		}
	}
}

// A temporary file a killed Write left behind is not swept and does not
// disturb a later Write (ADR 0021: no sweep of crash leftovers).
func TestPreexistingLeftoverTempFile(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	leftover := f + ".tmp-0123456789abcdef"
	if err := os.WriteFile(leftover, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Write(f, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, f); got != "new" {
		t.Fatalf("content %q", got)
	}
	if got := readFile(t, leftover); got != "stale" {
		t.Fatalf("leftover changed: %q", got)
	}
	if left := temps(t, dir); len(left) != 1 || left[0] != filepath.Base(leftover) {
		t.Fatalf("temporary files = %v, want only the leftover", left)
	}
}
