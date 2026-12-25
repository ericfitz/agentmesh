package oauth

import (
	"errors"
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

// Check returns why (clientID, addr) may not try now, without charging it: a
// 429 *Error once its failed attempts are used up, or an error when addr is
// empty, which means AddressLimit is not in the chain: nothing authenticates
// without the limit (api-32). A nil a limits nothing.
func (a *Attempts) Check(clientID, addr string) error {
	if a == nil {
		return nil
	}
	if addr == "" {
		return errors.New("oauth: no source address for the attempt limit")
	}
	if ra, blocked := a.l.Exhausted(attemptKey(clientID, addr)); blocked {
		return TooManyRequests(ra)
	}
	return nil
}

// Fail records one failed authentication attempt for (clientID, addr). It
// does nothing on a nil a.
func (a *Attempts) Fail(clientID, addr string) {
	if a != nil {
		a.l.Charge(attemptKey(clientID, addr), 1)
	}
}
