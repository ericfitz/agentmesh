package main

import (
	"strings"
	"testing"
)

func TestRun_Arguments(t *testing.T) {
	none := func(string) string { return "" }
	if err := run(nil, none); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("no arguments: %v", err)
	}
	if err := run([]string{"a", "b", "c"}, none); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("three arguments: %v", err)
	}
}

func TestRun_NoFactsFails(t *testing.T) {
	none := func(string) string { return "" }
	err := run([]string{t.TempDir(), t.TempDir()}, none)
	if err == nil || !strings.Contains(err.Error(), "not known") {
		t.Fatalf("without CHECK_* facts: %v", err)
	}
}

func TestRun_MissingSnapshotsFail(t *testing.T) {
	env := map[string]string{"CHECK_HEAD": strings.Repeat("a", 40), "CHECK_MERGE_BASE": strings.Repeat("b", 40), "CHECK_TREE": "clean", "CHECK_STATE": strings.Repeat("c", 64)}
	err := run([]string{t.TempDir(), t.TempDir()}, func(k string) string { return env[k] })
	if err == nil || !strings.Contains(err.Error(), "snapshot is missing") {
		t.Fatalf("empty directories: %v", err)
	}
}
