// Package access holds the authenticated caller and, from part 2 on, the
// access rules.
package access

import "time"

// Kind is an identity's kind.
type Kind string

// The identity kinds.
const (
	Agent  Kind = "agent"
	Human  Kind = "human"
	Server Kind = "server"
)

// Principal is the identity a request was authenticated as.
type Principal struct {
	IdentityID     int64
	Name           string
	Kind           Kind
	Admin          bool
	ScopeID        *int64
	TokenExpiresAt time.Time
}
