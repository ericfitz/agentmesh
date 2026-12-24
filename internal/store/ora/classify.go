package ora

import (
	"errors"
	"fmt"
	"slices"

	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Describe labels err with op and its ORA- code, or its class when it is
// not a server error (dialect.Describe).
func Describe(op string, err error) error {
	code := ""
	var oe *network.OracleError
	if errors.As(err, &oe) {
		code = fmt.Sprintf("ORA-%05d", oe.ErrCode)
	}
	return dialect.Describe(op, err, code, Classify(err))
}

// Classify sorts an Oracle error by its ORA- code, and the shared Go-level
// errors with dialect.ClassifyGo. go-ora's ErrConnReset (the break it sends
// after a cancel, on a session that stays usable) is Other. A connection error
// go-ora reports only as text (lostText) is LostConnection.
func Classify(err error) dialect.Class {
	if err == nil {
		return dialect.Other
	}
	var oe *network.OracleError
	if errors.As(err, &oe) {
		return codeClass(oe.ErrCode)
	}
	if errors.Is(err, network.ErrConnReset) {
		return dialect.Other
	}
	c, ok := dialect.ClassifyGo(err)
	if !ok && lostText(err) {
		return dialect.LostConnection
	}
	return c
}

// lostText reports whether err's tree holds an error whose whole text is one
// go-ora (its network package) uses for a lost or refused connection. The
// driver exports no values for them. Two of its texts never reach a caller and
// are not listed: "attempt to write on closed connection" (setting the
// deadline, under the same lock, fails first) and "no available servers to
// connect to" (an empty server list is refused when the config is parsed).
func lostText(err error) bool {
	if err == nil {
		return false
	}
	switch err.Error() {
	case "attempt to set timeout on closed connection",
		"closed connection",
		"connection refused by the server due to unknown reason",
		"not data packet": // the connection dropped inside a listener's redirect
		return true
	}
	switch u := err.(type) { //nolint:errorlint // walks the tree itself
	case interface{ Unwrap() error }:
		return lostText(u.Unwrap())
	case interface{ Unwrap() []error }:
		return slices.ContainsFunc(u.Unwrap(), lostText)
	}
	return false
}

func codeClass(code int) dialect.Class {
	switch code {
	case 1:
		return dialect.UniqueViolation
	case 30006, 54:
		return dialect.LockTimeout
	case 8177, 1555: // 1555: snapshot too old; a fresh transaction reads a new snapshot
		return dialect.Serialization
	case 60:
		return dialect.Deadlock
	// The instance is down, starting, stopping or restricted, the listener
	// refused the connection, or the session was ended.
	case 28, 603, 1012, 1014, 1033, 1034, 1035, 1089, 1090, 1092, 1109, 2392, 2396, 2399, 3113, 3114, 3135,
		12500, 12505, 12506, 12514, 12521, 12525, 12526, 12527, 12528, 12529, 12537, 12541, 12547, 12564, 12570, 12571,
		16456, 25408:
		return dialect.LostConnection
	case 1400, 1407, 1438, 2291, 2292, 12899, 2290:
		return dialect.Constraint
	case 18, 20, 2391, 12516, 12518, 12519, 12520, 12531, 12540, 12549:
		return dialect.SessionLimit
	case 1031, 942, 41900: // 41900: "missing <privilege> privilege on <object>" (23ai)
		return dialect.Privilege
	}
	return dialect.Other
}
