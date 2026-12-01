package diaglog

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func touch(t *testing.T, path string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestSweepRemovesDeadAndOld(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	fresh := now.Add(-time.Hour)
	old := now.Add(-8 * 24 * time.Hour)
	deadOld := filepath.Join(dir, "mcp-100.log")
	deadOldBackup := filepath.Join(dir, "mcp-100-2026-11-01T10-00-00.000.log")
	deadOldHook := filepath.Join(dir, "hook-101.log")
	deadFresh := filepath.Join(dir, "mcp-102.log")
	deadFreshHook := filepath.Join(dir, "hook-103.log")
	deadFreshBackup := filepath.Join(dir, "tui-104-2026-12-01T10-00-00.000.log")
	oldLiveBackup := filepath.Join(dir, "tui-200-2026-11-01T10-00-00.000.log") // old backup of a live pid
	touch(t, deadOld, old)
	touch(t, deadOldBackup, old)
	touch(t, deadOldHook, old)
	touch(t, deadFresh, fresh)
	touch(t, deadFreshHook, fresh)
	touch(t, deadFreshBackup, fresh)
	touch(t, oldLiveBackup, old)
	n, err := Sweep(dir, func(pid int) bool { return pid == 200 }, now)
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Fatalf("removed = %d, want 4", n)
	}
	for _, p := range []string{deadOld, deadOldBackup, deadOldHook, oldLiveBackup} {
		if exists(p) {
			t.Fatalf("%s survived", p)
		}
	}
	for _, p := range []string{deadFresh, deadFreshHook, deadFreshBackup} {
		if !exists(p) {
			t.Fatalf("%s (dead pid, younger than %d days) was removed", p, MaxAgeDays)
		}
	}
}

func TestSweepKeepsLive(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	live := filepath.Join(dir, "mcp-300.log")
	liveBackup := filepath.Join(dir, "mcp-300-2026-12-01T10-00-00.000.log")
	touch(t, live, now.Add(-time.Minute))
	touch(t, liveBackup, now.Add(-time.Hour))
	n, err := Sweep(dir, func(int) bool { return true }, now)
	if err != nil || n != 0 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if !exists(live) || !exists(liveBackup) {
		t.Fatal("live files removed")
	}
	if n, err := Sweep(filepath.Join(dir, "missing"), func(int) bool { return false }, now); err != nil || n != 0 {
		t.Fatalf("missing dir: n=%d err=%v", n, err)
	}
}

func TestSweepIgnoresSymlinkAndOutsiders(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "logs")
	outside := filepath.Join(root, "outside")
	for _, d := range []string{dir, outside} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	old := now.Add(-30 * 24 * time.Hour)
	target := filepath.Join(outside, "mcp-1.log")
	touch(t, target, old)
	if runtime.GOOS != "windows" {
		if err := os.Symlink(target, filepath.Join(dir, "mcp-1.log")); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(dir, "tui-2.log")
		if err := os.Symlink(outside, linkDir); err != nil {
			t.Fatal(err)
		}
	}
	others := []string{"hook.log", "notes.txt", "mcp-abc.log", "mcp-5.log.bak", "mcp-5-garbage.log", "-5.log", "foo-5.log"}
	for _, n := range others {
		touch(t, filepath.Join(dir, n), old)
	}
	if err := os.Mkdir(filepath.Join(dir, "mcp-6.log.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	n, err := Sweep(dir, func(int) bool { return false }, now)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("removed = %d, want 0", n)
	}
	if !exists(target) {
		t.Fatal("symlink target outside dir removed")
	}
	for _, n := range others {
		if !exists(filepath.Join(dir, n)) {
			t.Fatalf("%s removed", n)
		}
	}
}

func TestListSorted(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	touch(t, filepath.Join(dir, "tui-2.log"), now)
	touch(t, filepath.Join(dir, "mcp-1.log"), now)
	touch(t, filepath.Join(dir, "other.txt"), now)
	got, err := List(dir)
	if err != nil || len(got) != 2 || got[0] != filepath.Join(dir, "mcp-1.log") || got[1] != filepath.Join(dir, "tui-2.log") {
		t.Fatalf("got %v err %v", got, err)
	}
	if got, err := List(filepath.Join(dir, "nope")); err != nil || len(got) != 0 {
		t.Fatalf("missing: %v %v", got, err)
	}
}

func TestSweepLiveCurrentFileKeptRegardlessOfAge(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-30 * 24 * time.Hour)
	cur := filepath.Join(dir, "mcp-400.log")
	backup := filepath.Join(dir, "mcp-400-2026-11-01T10-00-00.000.log")
	touch(t, cur, old)
	touch(t, backup, old)
	n, err := Sweep(dir, func(int) bool { return true }, now)
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if !exists(cur) {
		t.Fatal("live current file removed")
	}
	if exists(backup) {
		t.Fatal("old backup survived")
	}
}
