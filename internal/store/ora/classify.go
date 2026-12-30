package ora

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sijms/go-ora/v3/network"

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
		return codeClass(errCode(oe))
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

// CallCanceled reports the errors go-ora gives for a call it canceled: the
// server's ORA-01013, or the driver's own connection break.
func CallCanceled(err error) bool {
	var oe *network.OracleError
	if errors.As(err, &oe) {
		return errCode(oe) == 1013
	}
	return errors.Is(err, network.ErrConnReset)
}

// errCode is oe's ORA- code. A text search reports a cancel or a snapshot too
// old inside ORA-29902 or ORA-29903 (error in executing ODCIIndexStart or
// ODCIIndexFetch), as a further line of the message; those two codes are taken
// from there.
func errCode(oe *network.OracleError) int {
	if oe.ErrCode == 29902 || oe.ErrCode == 29903 {
		switch {
		case strings.Contains(oe.ErrMsg, "ORA-01013:"):
			return 1013
		case strings.Contains(oe.ErrMsg, "ORA-01555:"):
			return 1555
		}
	}
	return oe.ErrCode
}

// lostText reports whether err's tree holds an error whose text go-ora uses
// for a lost or refused connection, a failed encryption negotiation, or a
// protocol stream it has lost its place in (the session is unusable). The
// driver exports no values for them. Two of its texts never reach a caller and
// are not listed: "attempt to write on closed connection" (setting the
// deadline, under the same lock, fails first) and "no available servers to
// connect to" (an empty server list is refused when the config is parsed).
func lostText(err error) bool {
	return dialect.AnyText(err, func(text string) bool {
		switch text {
		case "attempt to set timeout on closed connection",
			"closed connection",
			"connection refused by the server due to unknown reason",
			"not data packet": // the connection dropped inside a listener's redirect
			return true
		}
		return slices.ContainsFunc(lostPrefixes, func(p string) bool { return strings.HasPrefix(text, p) })
	})
}

// lostPrefixes start go-ora's texts that end in a number or a detail.
var lostPrefixes = []string{
	"advanced negotiation error: ",
	"TTC error: received code ",
	"receive abnormal packet type ",
	"unsupported packet type: ",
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
		12500, 12505, 12506, 12514, 12521, 12523, 12525, 12526, 12527, 12528, 12529, 12537, 12541, 12547, 12564, 12570, 12571,
		16456, 25408:
		return dialect.LostConnection
	// 2091: the commit rolled the transaction back; here that is a deferred
	// foreign key (2291 or 2292).
	case 1400, 1407, 1438, 2091, 2291, 2292, 12899, 2290:
		return dialect.Constraint
	case 18, 20, 2391, 12516, 12518, 12519, 12520, 12531, 12540, 12549:
		return dialect.SessionLimit
	// A null or wrong password, no CREATE SESSION, a locked account, an
	// expired password, and one in its grace period (28002: only a warning to
	// Oracle, but go-ora fails the login on it).
	case 1005, 1017, 1045, 28000, 28001, 28002:
		return dialect.LoginRefused
	case 1031, 942, 41900: // 41900: "missing <privilege> privilege on <object>" (23ai)
		return dialect.Privilege
	}
	return dialect.Other
}
