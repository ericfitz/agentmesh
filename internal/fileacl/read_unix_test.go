//go:build unix

package fileacl

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadOwnerOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "k.pem")
	for _, mode := range []os.FileMode{0o644, 0o640, 0o604, 0o660} {
		if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		_, err := ReadOwnerOnly(path, "the thing")
		if err == nil || !strings.Contains(err.Error(), "chmod 600 "+path) || !strings.Contains(err.Error(), "holds the thing") {
			t.Errorf("mode %#o: err = %v, want a refusal naming the path, the content and chmod 600", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0o600, 0o400} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		if b, err := ReadOwnerOnly(path, "x"); err != nil || string(b) != "secret" {
			t.Errorf("mode %#o: %q, %v", mode, b, err)
		}
	}
	if _, err := ReadOwnerOnly(dir, "x"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("a directory: %v", err)
	}
	if _, err := ReadOwnerOnly(filepath.Join(dir, "absent"), "x"); err == nil || strings.Count(err.Error(), "absent") != 1 {
		t.Errorf("a missing file: %v (want the path once)", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadOwnerOnly(link, "x"); err == nil {
		t.Error("a symlink to a 0644 file passed")
	}
}
