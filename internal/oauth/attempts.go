package oauth

import (
	"time"

	"github.com/ericfitz/agentmesh/internal/name"
	"github.com/ericfitz/agentmesh/internal/ratelimit"
)

// Attempts rate-limits failed authentication attempts per (client_id, source
// address) (api-32). Successful attempts never consume tokens; only Fail
// charges a bucket. When clientID is empty or does not match the name grammar
// (glossary-03), the attempt is keyed under the source address alone so
// attacker-chosen strings never expand the key table.
type Attempts struct{ l *ratelimit.Limiter }

// NewAttempts returns a failed-attempt limiter allowing perMinute failures per
// (client_id, source address) key. Panics on non-positive perMinute or nil now.
func NewAttempts(perMinute int, now func() time.Time) *Attempts {
	return &Attempts{l: ratelimit.New(perMinute, ratelimit.DefaultMaxKeys, now)}
}

func attemptKey(clientID, addr string) string {
	if name.ValidComponent(clientID) {
		return "c:" + clientID + "\x00" + addr
	}
	return "a:" + addr
}

// Blocked reports whether (clientID, addr) has exhausted its failed-attempt
// budget, without charging a token.
func (a *Attempts) Blocked(clientID, addr string) (retryAfter time.Duration, blocked bool) {
	return a.l.Exhausted(attemptKey(clientID, addr))
}

// Fail records one failed authentication attempt for (clientID, addr).
func (a *Attempts) Fail(clientID, addr string) {
	a.l.Charge(attemptKey(clientID, addr), 1)
}
