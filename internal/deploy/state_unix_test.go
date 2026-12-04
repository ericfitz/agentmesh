//go:build !windows

package deploy

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteSecretMode(t *testing.T) {
	p := filepath.Join(t.TempDir(), "secret")
	// A pre-existing wider file is replaced by an owner-only one.
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeSecret(p, []byte("new")); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", st.Mode().Perm())
	}
}
