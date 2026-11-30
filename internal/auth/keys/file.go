package keys

import (
	"fmt"

	"github.com/ericfitz/agentmesh/internal/atomicfile"
)

// WriteFile writes pem to path with replace semantics (Decision 22) through
// atomicfile.Write: a temporary file "<path>.tmp-<16 hex>" at mode 0600 in the
// same directory, synced and renamed over path, with the bounded Windows
// rename retry. No temp file survives an error. The error is the failing
// call's own, which names the path, so WriteFile adds no path of its own.
func WriteFile(path string, pem []byte) error {
	if err := atomicfile.Write(path, pem, 0o600); err != nil {
		return fmt.Errorf("keys: write: %w", err)
	}
	return nil
}
