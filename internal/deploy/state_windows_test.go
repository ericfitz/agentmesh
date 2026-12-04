//go:build windows

package deploy

import (
	"path/filepath"
	"testing"

	"github.com/ericfitz/agentmesh/internal/fileacl/acltest"
)

func TestWriteSecretOwnerOnlyWindows(t *testing.T) {
	p := filepath.Join(t.TempDir(), "secret")
	if err := writeSecret(p, []byte("x")); err != nil {
		t.Fatal(err)
	}
	acltest.AssertOwnerOnly(t, p)
}
