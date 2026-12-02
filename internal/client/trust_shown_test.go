package client

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/trust"
)

// TestRefusedCRLRecordIsMarkedShown: the Warn that pairs with a notice carries
// AttrShown, so the TUI's stderr tee prints the warning once (issue #76 item 4).
func TestRefusedCRLRecordIsMarkedShown(t *testing.T) {
	var buf bytes.Buffer
	var said []string
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	reportRefused(func(s string) { said = append(said, s) }, log, "p", trust.Report{Refused: []trust.RefusedCRL{{Held: 5, Got: 3}}})
	if len(said) != 1 {
		t.Fatalf("notices %v, want 1", said)
	}
	if !strings.Contains(buf.String(), `"`+AttrShown+`":true`) {
		t.Fatalf("record %q lacks %s", buf.String(), AttrShown)
	}
}
