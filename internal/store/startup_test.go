package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/pg"
)

// unknownEngine is a dialect whose engine is neither of the supported ones.
type unknownEngine struct{ pg.Dialect }

func (unknownEngine) Engine() dialect.Engine { return "sqlite" }

func TestCheckStartup_RefusesUnknownEngine(t *testing.T) {
	// No pool: the refusal comes before any statement.
	err := CheckStartup(t.Context(), &DB{d: unknownEngine{}, owner: "o"})
	if err == nil || errors.Is(err, ErrLoginOwnsSchema) || !strings.Contains(err.Error(), `unknown engine "sqlite"`) {
		t.Fatalf("CheckStartup = %v, want the unknown-engine refusal", err)
	}
}

func TestVersionMismatchError_Text(t *testing.T) {
	e := &VersionMismatchError{Have: 3, Want: 12}
	if got, want := e.Error(), "schema version 3, this server needs 12: run agentmesh-server admin schema apply"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}

// Apply cannot downgrade: a newer stored version needs a newer server.
func TestVersionMismatchError_NewerSchema(t *testing.T) {
	e := &VersionMismatchError{Have: 13, Want: 12}
	if got, want := e.Error(), "schema version 13, this server needs 12: upgrade the server, or, if the database was created before the first release, drop and recreate it"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
}
