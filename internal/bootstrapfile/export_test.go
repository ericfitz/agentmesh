package bootstrapfile

import "github.com/ericfitz/agentmesh/internal/secret"

// ParseWithReader is a test-only entry point for fuzzing so fuzzed YAML paths
// never touch the host filesystem.
func ParseWithReader(label string, data []byte, readSecret func(string) (secret.String, error)) (File, error) {
	return parseWithReader(label, data, readSecret)
}
