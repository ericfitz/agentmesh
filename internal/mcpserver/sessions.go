package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/filelock"
	"github.com/ericfitz/agentmesh/internal/procs"
	"github.com/ericfitz/agentmesh/internal/sessionstate"
)

// The session registry and the state file (Decisions 41, 78, 79; Milestone 6
// choice 10).
//
// State (Definition of Done D):
//   - Second run: a restart under the same harness finds the primary state
//     file whose MCP server is dead and resumes that session; the file is
//     rewritten with the new pid, and the session id and token are unchanged.
//   - Repeated register: a hintless register while this server already holds
//     its primary session (Claude Code's /clear) resumes that session, so the
//     harness keeps exactly one primary file; a hinted one is always new.
//   - Overlapping runs: two servers under one harness each mark their own
//     first hintless session primary; the harness's hooks take the earliest
//     opened_at. register runs under an exclusive lock on the sessions
//     directory, so two restarting servers cannot resume the same file: the
//     second finds the file already carrying the first's live pid.
//   - After a failed run: an exit, clean or not, leaves the files. A file whose
//     session was closed elsewhere, or swept past retention, is replaced by a
//     fresh session on the next register; a swept one is also replaced when a
//     tool uses its id (the bus answers not_found), keeping its primary mark. Only close_session removes a file
//     on purpose; Run's Sweep removes the files of dead servers and harnesses.

// findResumable returns the primary state file a restarted server should
// resume: this harness's, on this profile and identity, whose MCP server is
// dead, the earliest opened. The caller holds s.smu and the directory lock.
func (s *server) findResumable(dataDir string, r client.Resolved) *sessionstate.File {
	if s.harness.Pid <= 0 {
		return nil
	}
	all, err := sessionstate.List(dataDir)
	if err != nil {
		s.log.Warn("listing session state files failed", "err", err)
	}
	for i := range all {
		f := all[i]
		if !f.Primary || f.Profile != r.Profile.Name || f.Identity != r.Identity {
			continue
		}
		if f.HarnessPID != s.harness.Pid || (s.harness.Start != 0 && f.HarnessStart != 0 && f.HarnessStart != s.harness.Start) {
			continue
		}
		if f.MCPPID == s.self || procs.Alive(s.tbl, procs.Ref{Pid: f.MCPPID}) {
			continue
		}
		if _, mine := s.files[f.Session]; mine {
			continue
		}
		return &f
	}
	return nil
}

// ownPrimary returns this server's own primary session on r's profile and
// identity (a copy of its registry entry), or nil. The caller holds s.smu.
func (s *server) ownPrimary(r client.Resolved) *sessionstate.File {
	for _, f := range s.files {
		if f.Primary && f.MCPPID == s.self && f.Profile == r.Profile.Name && f.Identity == r.Identity {
			f := f
			return &f
		}
	}
	return nil
}

// lockDir takes the exclusive cross-process lock register runs under.
func lockDir(dataDir string) (func(), error) {
	dir := sessionstate.Dir(dataDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".register.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := filelock.Lock(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

// fileFor returns the state of session id: this server's registry first, then
// the file on disk when it belongs to this bus (a session opened by an
// earlier server under the same harness, whose id the model still holds).
func (s *server) fileFor(dataDir string, r client.Resolved, id string) (sessionstate.File, bool) {
	s.smu.Lock()
	f, ok := s.files[id]
	s.smu.Unlock()
	if ok {
		return f, true
	}
	f, err := sessionstate.ReadHeader(dataDir, id)
	if err != nil || f.Profile != r.Profile.Name || f.Identity != r.Identity {
		return sessionstate.File{}, false
	}
	s.smu.Lock()
	s.files[id] = f
	s.smu.Unlock()
	return f, true
}

// resumeLapsed opens the session's stored resume token once. It returns the
// session id to retry with (ok false: no token is known, the caller keeps its
// original error). A token past retention yields a fresh session under a new
// id; the state file is replaced and the caller reports it.
func (s *server) resumeLapsed(ctx context.Context, c *client.Conn, id string) (newID string, ok bool, err error) {
	dataDir, err := s.dataDir()
	if err != nil {
		return "", false, err
	}
	f, found := s.fileFor(dataDir, c.Resolved, id)
	if !found || f.ResumeToken == "" {
		return "", false, nil
	}
	sess, err := c.Bus.Open(ctx, bus.OpenSessionInput{ResumeToken: f.ResumeToken})
	if err != nil {
		return "", false, err
	}
	s.smu.Lock()
	defer s.smu.Unlock()
	if sess.ID == id {
		if f.DisplayName != sess.DisplayName || f.ResumeToken != sess.ResumeToken {
			f.DisplayName, f.ResumeToken = sess.DisplayName, sess.ResumeToken
			keepParked(dataDir, &f)
			if err := s.putLocked(dataDir, f); err != nil {
				return "", false, bus.Internal(err)
			}
		}
		return id, true, nil
	}
	keepParked(dataDir, &f) // before the old file goes
	s.forgetLocked(dataDir, id)
	_ = sessionstate.Remove(dataDir, id)
	nf := f
	nf.Session, nf.DisplayName, nf.ResumeToken = sess.ID, sess.DisplayName, sess.ResumeToken
	nf.OpenedAt, nf.MCPPID = s.nowMs(), s.self
	if err := s.putLocked(dataDir, nf); err != nil {
		return "", false, bus.Internal(err)
	}
	if nf.Primary {
		s.havePrimary = true
	}
	return sess.ID, true, nil
}

// putLocked writes f and records it in the registry; s.smu is held.
//
// A record whose file is gone or does not decode strictly (Write would carry no
// delivery members over) takes a new open time: a record with the old open time
// and no seen set could not tell a replay from a first delivery (section 4.13,
// Decision 40). It is Read, not ReadHeader: ReadHeader skips the members.
func (s *server) putLocked(dataDir string, f sessionstate.File) error {
	if _, err := sessionstate.Read(dataDir, f.Session); err != nil {
		f.OpenedAt = s.nowMs()
	}
	f.LogFile = s.o.logPath
	if err := sessionstate.Write(dataDir, f); err != nil {
		return fmt.Errorf("writing the session state file: %w", err)
	}
	s.files[f.Session] = f
	return nil
}

// dropFile removes the state file of id and forgets it. Dropping this
// server's primary session frees the mark, so the next register without a
// hint is the harness's primary session again.
func (s *server) dropFile(dataDir, id string) error {
	s.smu.Lock()
	defer s.smu.Unlock()
	s.forgetLocked(dataDir, id)
	return sessionstate.Remove(dataDir, id)
}

// forgetLocked drops id from the registry and clears havePrimary when id was
// this server's primary session; s.smu is held. The registry is checked first
// and the file on disk second, for a session this server adopted by id.
func (s *server) forgetLocked(dataDir, id string) {
	f, ok := s.files[id]
	if !ok {
		var err error
		if f, err = sessionstate.ReadHeader(dataDir, id); err != nil {
			return
		}
	}
	delete(s.files, id)
	if f.Primary && f.MCPPID == s.self {
		s.havePrimary = false
	}
}

// withSession runs f against the session and, when the bus answers
// session_lapsed, resumes it once with the stored token and runs f again
// (choice 10). A not_found for a session this bus holds a state file for is
// a session swept past retention (the row is gone): the stored token then
// opens a fresh session that replaces the file, and the error names it. A
// not_found about anything else (the session still resumes under its id) is
// returned as it is, as is every other error and a second lapse.
func withSession[T any](ctx context.Context, s *server, session string, f func(b bus.Bus, id string) (T, error)) (T, error) {
	var zero T
	c, err := s.getConn()
	if err != nil {
		return zero, err
	}
	out, err := f(c.Bus, session)
	code := bus.CodeOf(err)
	if code != bus.CodeSessionLapsed && code != bus.CodeNotFound {
		return out, err
	}
	id, ok, rerr := s.resumeLapsed(ctx, c, session)
	if rerr != nil {
		return zero, rerr
	}
	if !ok {
		return out, err
	}
	if id != session {
		return zero, bus.Errorf(bus.CodeSessionLapsed, false,
			"session %s lapsed past retention and cannot resume; a new session %s was opened, pass it instead", session, id)
	}
	if code == bus.CodeNotFound {
		return out, err
	}
	return f(c.Bus, id)
}
