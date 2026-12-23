package ora

import (
	"errors"
	"fmt"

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
// after a cancel, on a session that stays usable) is Other.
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
	c, _ := dialect.ClassifyGo(err)
	return c
}

func codeClass(code int) dialect.Class {
	switch code {
	case 1:
		return dialect.UniqueViolation
	case 30006, 54:
		return dialect.LockTimeout
	case 8177:
		return dialect.Serialization
	case 60:
		return dialect.Deadlock
	case 28, 1012, 1033, 1034, 1089, 2396, 3113, 3114, 3135, 12528, 12537, 25408:
		return dialect.LostConnection
	case 1400, 1407, 1438, 2291, 2292, 12899, 2290:
		return dialect.Constraint
	case 18, 12516, 12520, 2391:
		return dialect.SessionLimit
	case 1031, 942, 41900: // 41900: "missing <privilege> privilege on <object>" (23ai)
		return dialect.Privilege
	}
	return dialect.Other
}
