package storetest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The walk to .local/ stops at the repository root: a .local/ above it (such
// as ~/.local) never counts.
func TestFindTestDBFile_StopsAtRepoRoot(t *testing.T) {
	outer := t.TempDir()
	if err := os.Mkdir(filepath.Join(outer, ".local"), 0o700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(outer, "repo")
	sub := filepath.Join(repo, "internal", "x")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := findTestDBFile(sub)
	if err == nil || !strings.Contains(err.Error(), ".local/") {
		t.Fatalf("err = %v; the walk went past the repository root", err)
	}
	// A worktree's .git is a file; it stops the walk the same way.
	if err := os.Remove(filepath.Join(repo, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := findTestDBFile(sub); err == nil {
		t.Fatal("the walk went past a worktree's root")
	}
	// Inside the root, .local/ is found.
	if err := os.Mkdir(filepath.Join(repo, ".local"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := findTestDBFile(sub)
	if err != nil || got != filepath.Join(repo, ".local", "test-db.json") {
		t.Errorf("got %q, %v", got, err)
	}
}
