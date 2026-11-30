package cmd

import "github.com/ericfitz/agentmesh/internal/fileacl"

// readOwnerOnly reads the intermediate key file through the shared owner-only
// check (fileacl.ReadOwnerOnly): the error names the path and the fix.
func readOwnerOnly(path string) ([]byte, error) {
	return fileacl.ReadOwnerOnly(path, "a private key")
}
