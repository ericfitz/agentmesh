// Package procs reads just enough of the process table to tell whether a
// process is still the one we remember: its parent, command name, and start
// time. The MCP server and the CLI use it to locate the harness that started
// them (Decision 41) and to notice its exit, without ever acting on a process that
// merely reuses the old pid.
package procs

import "errors"

// ErrGone means the process does not exist (any more).
var ErrGone = errors.New("process gone")

// Table reads the process table. System reads the real one; tests inject a
// fake. StartTime is opaque: only equality between two reads of the same pid
// is meaningful, and 0 means the platform cannot tell.
type Table interface {
	Parent(pid int) (int, error)
	Comm(pid int) (string, error)
	StartTime(pid int) (int64, error)
}

// System is the real process table of this machine.
var System Table = systemTable{}

// Ref identifies one process incarnation: a pid alone can be reused.
type Ref struct {
	Pid   int
	Start int64
}

// Self returns the Ref of the calling process.
func Self(t Table, pid int) Ref {
	start, _ := t.StartTime(pid) // 0 when unknown: matches any incarnation
	return Ref{Pid: pid, Start: start}
}

// Alive reports whether r's process exists and is the same incarnation: the
// start time still equals r.Start. A zero r.Start (unknown) matches any
// process with that pid.
func Alive(t Table, r Ref) bool {
	if r.Pid <= 0 {
		return false
	}
	start, err := t.StartTime(r.Pid)
	if err != nil {
		return false
	}
	return r.Start == 0 || start == 0 || start == r.Start
}

// AliveFunc answers whether a pid may still be running, for the sweeps of
// diagnostic logs (ADR 0022 plan ruling 3): the caller's own pid is alive, only a
// definite ErrGone makes a pid dead, and a table that cannot tell (any other
// error) leaves it alive.
func AliveFunc(t Table, self int) func(pid int) bool {
	return func(pid int) bool {
		if pid == self {
			return true
		}
		_, err := t.StartTime(pid)
		return !errors.Is(err, ErrGone)
	}
}
