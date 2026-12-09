// Package dialect is the seam between the shared SQL layer and each engine.
package dialect

// Engine names a database engine.
type Engine string

// The engines the store supports.
const (
	Postgres Engine = "postgres"
	Oracle   Engine = "oracle"
)

// Valid reports whether e is one of the supported engines.
func (e Engine) Valid() bool { return e == Postgres || e == Oracle }

// Dialect gives the engine-specific SQL text the shared layer needs.
type Dialect interface {
	Engine() Engine
	// Placeholder is the n-th (1-based) bind placeholder.
	Placeholder(n int) string
	// Now is an expression for the database clock in UTC.
	Now() string
	// SessionSetup is the statement that makes owner the session's schema for
	// unqualified names. owner must already match the owner pattern.
	SessionSetup(owner string) string
}
