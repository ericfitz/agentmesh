package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/handlers"
)

// TestOperationsFileCoversImplemented: every operation the server implements
// (handlers.Implemented, the set that decides what answers 501) is in
// api/cats-operations.txt, so the gate's slice phase fuzzes it with the full
// subset. An implemented operation missing from the file would otherwise be
// fuzzed with HappyPath alone. CATS_OPERATIONS_FILE names another file (the
// self-test scripts/tests/cats-operations.test.sh uses it).
func TestOperationsFileCoversImplemented(t *testing.T) {
	path := os.Getenv("CATS_OPERATIONS_FILE")
	if path == "" {
		path = filepath.Join("..", "..", "api", "cats-operations.txt")
	}
	raw, err := os.ReadFile(path) //nolint:gosec // a test reading its fixture
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, l := range strings.Split(string(raw), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			listed[l] = true
		}
	}
	impl, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	var missing []string
	for id := range impl {
		if !listed[id] {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("api/cats-operations.txt lacks implemented operation(s): %s (add them, so the gate fuzzes them with the full subset)", strings.Join(missing, ", "))
	}
	if !listed["getLiveness"] {
		t.Error("getLiveness must be listed")
	}
}
