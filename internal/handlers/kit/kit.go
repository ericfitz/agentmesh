// Package kit holds the helpers the handler packages share: the request's
// principal and session, the mapping of seam and store errors to problems,
// the idempotency key and the audit line. It holds no operation.
package kit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// Settings are the server settings a handler reads. Each duration carries
// its unit in the config key that sets it (api-03).
type Settings struct {
	Access                 access.Settings
	Registration           string // "open" or "enrollment"
	Issuer                 string // the issuer identifier (identity-29): public_base_url, or the loopback listener's origin
	AgentTokenLifetime     time.Duration
	RegistrationTokenGrace time.Duration // identity-72: 0 opens no window
	WatchMax               time.Duration
}

// Deps are what every handler package is built from.
type Deps struct {
	DB       *store.DB
	Log      *slog.Logger
	Settings Settings
	Sessions ports.SessionResolver
	Idem     ports.Idempotency
}

// Principal returns the request's authenticated principal, or an
// unauthenticated problem when the context holds none.
func Principal(ctx context.Context) (access.Principal, error) {
	p, ok := access.PrincipalFrom(ctx)
	if !ok {
		return access.Principal{}, problem.New(problem.Unauthenticated, "No valid token was presented.")
	}
	return p, nil
}

// IsAgent reports whether p is an agent (fail-closed: anything other than a
// human counts as an agent).
func IsAgent(p access.Principal) bool { return p.Kind() != access.Human }

// Session resolves the Agentmesh-Session header for p. Call it after the
// access decision and before the write transaction: a live session renews
// its lease in its own transaction (delivery-08).
// It returns nil, nil when header is nil, and on the check before a replay
// (Authorizer), which only checks the session again; not_found for a session that does
// not exist or is not p's; session_lapsed for a lapsed one (delivery-07).
func Session(ctx context.Context, d Deps, p access.Principal, header *string) (*access.SessionView, error) {
	if header == nil {
		return nil, nil
	}
	if d.Sessions == nil {
		return nil, problem.New(problem.Internal, problem.DetailInternal)
	}
	if ctx.Value(replayKey{}) != nil {
		// The request's first check renewed the session and noted it.
		if err := d.Sessions.CheckSession(ctx, p.IdentityID(), *header); err != nil {
			return nil, Problem(d, err)
		}
		return nil, nil
	}
	v, err := d.Sessions.ResolveSession(ctx, p.IdentityID(), *header)
	if err != nil {
		return nil, Problem(d, err)
	}
	NoteSession(ctx, v)
	return &v, nil
}

// NoteSession records a session the caller owns for the access log (log-02).
// Call it only once the session is resolved as the caller's own and any
// access decision allowed the operation. A session named in the path
// (touch, close) is logged even when lapsed, since the decision proved it the
// caller's; a lapsed Agentmesh-Session header stops at session_lapsed inside
// Session and is not logged.
func NoteSession(ctx context.Context, v access.SessionView) {
	middleware.NoteSession(ctx, storedelivery.FormatSessionID(v.ID()))
}

// NoteChannel records the stored name of a channel for the access log
// (log-02). Call it only after an access decision that requires visibility
// (see, read or write) allowed the operation: a denied or hidden channel is
// never logged. unsubscribe (access-15) and receive or watch filters can allow
// a caller who cannot see the channel, so they never call it.
func NoteChannel(ctx context.Context, ch access.ChannelView) {
	middleware.NoteChannel(ctx, ch.Name())
}

// SessionBeforeError handles a validation failure after access was granted
// but before Idem.Run. A session error takes precedence, and a request with
// a live header still counts as activity. Requests reaching Run renew there.
func SessionBeforeError(ctx context.Context, d Deps, p access.Principal, header *string, err error) error {
	if _, sessionErr := Session(ctx, d, p, header); sessionErr != nil {
		return sessionErr
	}
	return Problem(d, err)
}

// AllowAdmin refuses p unless op, an administrator's server operation, is
// allowed. It is for the check Idempotency.Run repeats before a replay; an
// operation's own decisions stay inline, where the handlers' guard test sees them.
func AllowAdmin(p access.Principal, op string) error {
	dec, err := access.Decide(&p, op, access.ServerFacts(op))
	if err != nil {
		return err
	}
	if !dec.Allowed() {
		return problem.New(dec.Code(), "Administrator access is required.")
	}
	return nil
}

// Problem returns err as a *problem.Error (api-11, api-12): a problem passes
// through; the seams' errors map to their codes; a store error is classified
// by the store's dialect; anything else is internal with the fixed detail,
// its text never returned. A store failure answered unavailable or internal is
// a middleware.StoreFailure around its problem. The result is never nil.
func Problem(d Deps, err error) error {
	if e, ok := errors.AsType[*problem.Error](err); ok && e != nil {
		return err // whole: it may be a middleware.StoreFailure
	}
	switch {
	case errors.Is(err, ports.ErrNotFound), errors.Is(err, ports.ErrSessionNotFound):
		return problem.New(problem.NotFound, "The object was not found.")
	case errors.Is(err, ports.ErrSessionLapsed):
		return problem.New(problem.SessionLapsed, "The session has lapsed.")
	case errors.Is(err, ports.ErrRetired):
		return problem.New(problem.Unauthenticated, "No valid token was presented.")
	case errors.Is(err, ports.ErrKeyMismatch):
		// api-73: another operation or body never succeeds on a retry.
		return problem.New(problem.Conflict, "The Idempotency-Key was used with another request.")
	case errors.Is(err, ports.ErrKeyInUse):
		// api-73: the one retryable conflict besides inspect-06: the first request with the key
		// is still running, so a retry replays it or, if it failed, runs again.
		e := problem.New(problem.Conflict, "A request with this Idempotency-Key is still in progress.")
		e.Retryable = true
		return e
	}
	if err == nil {
		return problem.New(problem.Internal, problem.DetailInternal)
	}
	commitUnknown := errors.Is(err, store.ErrCommitUnknown)
	class := dialect.Other
	switch {
	case d.DB != nil:
		class = d.DB.Class(err)
	default:
		if c, ok := dialect.ClassifyGo(err); ok {
			class = c
		}
	}
	if class == dialect.Other && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		class = dialect.LostConnection
	}
	p := middleware.StoreProblem(class, commitUnknown)
	f := middleware.StoreFailure{Problem: p, Class: class}
	switch {
	case commitUnknown:
		f.Mark = store.ErrCommitUnknown // audit marking reads it (#132)
	case class == dialect.Other && ora.CallCanceled(err):
		f.Mark = middleware.ErrCallCanceled
	case p.Code != problem.Unavailable && p.Code != problem.Internal:
		return p
	}
	return f
}

// Idem returns the request's Idempotency-Key ("" when it carries none) and
// the fingerprint of the request, both set by the chain's idempotency step.
func Idem(ctx context.Context) (key string, fingerprint [32]byte) {
	key, fingerprint, _ = middleware.IdemFrom(ctx)
	return key, fingerprint
}

// Audit writes one administrative-action line (log-05): level info, audit
// true, the operation, the acting identity, the target and the outcome. It
// never takes a secret: the caller passes names and ids only.
func Audit(ctx context.Context, log *slog.Logger, operation, target, outcome string, attrs ...slog.Attr) {
	if log == nil {
		return
	}
	a := []slog.Attr{
		slog.Bool("audit", true),
		slog.String("request_id", middleware.RequestIDFrom(ctx)),
		slog.String("operation", operation),
		slog.String("target", target),
		slog.String("outcome", outcome),
	}
	if p, ok := access.PrincipalFrom(ctx); ok {
		a = append(a, slog.Int64("identity_id", p.IdentityID()), slog.String("actor", p.Name()))
	}
	for _, at := range attrs {
		switch at.Key {
		case "audit", "outcome", "operation", "target", "request_id", "identity_id", "actor":
			continue // the fixed keys are the caller's to read, never to repeat
		}
		a = append(a, at)
	}
	// Detach request cancellation so an audit line (especially for an unknown
	// commit outcome caused by a canceled or expired request) is still written
	// even by context-aware slog handlers (#132).
	log.LogAttrs(context.WithoutCancel(ctx), slog.LevelInfo, "audit", a...)
}

// Attempt records one administrative attempt by a caller who passed the
// administrator check (log-05, ADR 0005 Decision 34). A handler begins it
// right after that gate and finishes it with defer, so every later return
// writes exactly one audit line: the outcome is "ok" or the problem code
// answered. A refusal of the caller itself (forbidden, unauthenticated) is an
// ordinary refused request and writes none.
type Attempt struct {
	ctx    context.Context
	log    *slog.Logger
	op     string
	target string
	attrs  []slog.Attr
	skip   bool
}

// BeginAttempt starts the attempt of an operation. Call it after the
// administrator decision allowed the caller and before any later return.
func BeginAttempt(ctx context.Context, log *slog.Logger, operation string) *Attempt {
	return &Attempt{ctx: ctx, log: log, op: operation}
}

// Target sets the audit target. Pass only a name that passed validation, an
// integer id or a fixed value, never request text that was not validated.
func (a *Attempt) Target(target string) { a.target = target }

// Attr adds an attribute to the line (the fixed keys stay the caller's to read).
// As with Target, pass only a name that passed validation, an integer id or a
// fixed value, never request text that was not validated.
func (a *Attempt) Attr(at slog.Attr) { a.attrs = append(a.attrs, at) }

// Skip drops the line: the attempt repeats one already audited (an
// idempotent replay).
func (a *Attempt) Skip() { a.skip = true }

// Finish writes the line. Use it as `defer a.Finish(&err)` with err the
// handler's named error result. A panic is recorded as internal and goes on.
// commit_unknown=true means a commit during the request had an unknown
// outcome. It may have been a session lease renewal or an idempotency
// receipt. The administrator's write may never have started. Check the
// target's state before retrying.
func (a *Attempt) Finish(errp *error) {
	if r := recover(); r != nil {
		a.write(string(problem.Internal))
		panic(r)
	}
	var err error
	if errp != nil {
		err = *errp
	}
	outcome := "ok"
	var extra []slog.Attr
	if err != nil {
		code := problem.From(err).Code
		if code == problem.Forbidden || code == problem.Unauthenticated {
			return
		}
		outcome = string(code)
		if errors.Is(err, store.ErrCommitUnknown) {
			extra = append(extra, slog.Bool("commit_unknown", true))
		}
	}
	a.write(outcome, extra...)
}

func (a *Attempt) write(outcome string, extra ...slog.Attr) {
	if a.skip {
		return
	}
	attrs := a.attrs
	if len(extra) > 0 {
		attrs = make([]slog.Attr, 0, len(a.attrs)+len(extra))
		attrs = append(attrs, a.attrs...)
		attrs = append(attrs, extra...)
	}
	Audit(a.ctx, a.log, a.op, a.target, outcome, attrs...)
}

// AuthorizeChannel repeats the channel decision for op, before a write runs or
// is replayed (Authorizer).
func AuthorizeChannel(ctx context.Context, d Deps, s *channels.Store, p access.Principal, op string, channel int64) error {
	ch, acl, sub, err := s.Load(ctx, d.DB.SQL(), p.IdentityID(), channel)
	if err != nil {
		return err
	}
	dec, err := access.DecideChannel(&p, op, ch.View, acl, sub, d.Settings.Access)
	if err != nil {
		return err
	}
	if !dec.Allowed() {
		return Denied(dec)
	}
	return nil
}

// LockChannel locks the channel's row and reads its ACL and the caller's
// subscription under it.
func LockChannel(ctx context.Context, tx *sql.Tx, s *channels.Store, callerID, channel int64) (access.ChannelView, []access.Entry, bool, error) {
	ch, err := s.LockLive(ctx, tx, channel)
	if err != nil {
		return access.ChannelView{}, nil, false, err
	}
	acl, err := s.ACL(ctx, tx, channel)
	if err != nil {
		return access.ChannelView{}, nil, false, err
	}
	sub, err := s.IsSubscribed(ctx, tx, callerID, channel)
	return ch.View, acl, sub, err
}

// LockCaller locks the caller's identities row and the others' in ascending id
// (idrow.LockAll), answers unauthenticated when the caller is retired or is the
// server identity, and returns the caller rebuilt from the locked row (current
// admin flag and scope) with the others' views. A handler decides again with
// the returned principal before it writes.
//
// idrow.LockAll leaves an id with no row out of its result: every requested
// id must be in it, or LockCaller answers ports.ErrNotFound (an id that is not
// positive too). On any error the returned principal is the zero value, never p.
func LockCaller(ctx context.Context, d Deps, tx *sql.Tx, p access.Principal, others ...int64) (access.Principal, map[int64]access.IdentityView, error) {
	if d.DB == nil {
		return access.Principal{}, nil, errors.New("kit: LockCaller needs a store")
	}
	ids := append([]int64{p.IdentityID()}, others...)
	rows, err := idrow.LockAll(ctx, tx, d.DB.Dialect(), ids...)
	if err != nil {
		return access.Principal{}, nil, err
	}
	return rebuild(p, rows, others)
}

// rebuild judges the locked rows: every requested id present, the caller live
// and not the server identity. It is LockCaller's decision, apart from the
// locking.
func rebuild(p access.Principal, rows map[int64]access.IdentityView, others []int64) (access.Principal, map[int64]access.IdentityView, error) {
	for _, id := range append([]int64{p.IdentityID()}, others...) {
		if _, ok := rows[id]; id <= 0 || !ok {
			return access.Principal{}, nil, ports.ErrNotFound
		}
	}
	current, err := RefreshCaller(p, rows[p.IdentityID()])
	if err != nil {
		return access.Principal{}, nil, err
	}
	out := make(map[int64]access.IdentityView, len(others))
	for _, id := range others {
		out[id] = rows[id]
	}
	return current, out, nil
}

// replayKey marks the context of the check that precedes a replay.
type replayKey struct{}

// Authorizer builds Idem.Run's authorize from check, which decides on *p and
// resolves the named session. The first call uses the principal the request
// authenticated with. A later one precedes a replay (api-51): it refreshes *p
// from the identities row first, so check, and the handler's own rendering of
// the replay, see the caller's current state. Session does not renew again.
func Authorizer(d Deps, p *access.Principal, check func(ctx context.Context) error) func(ctx context.Context) error {
	first := true
	return func(ctx context.Context) error {
		if !first {
			me, err := idrow.View(ctx, d.DB.SQL(), d.DB.Dialect(), p.IdentityID())
			if err != nil {
				return err
			}
			current, err := RefreshCaller(*p, me)
			if err != nil {
				return err
			}
			*p = current
			ctx = context.WithValue(ctx, replayKey{}, true)
		}
		first = false
		return check(ctx)
	}
}

// RefreshCaller updates the authenticated caller from a fresh identity row.
// Callers that mutate state must use LockCaller to obtain the row under lock.
func RefreshCaller(p access.Principal, me access.IdentityView) (access.Principal, error) {
	if me.ID() != p.IdentityID() || me.Retired() || me.Kind() == access.Server {
		return access.Principal{}, problem.New(problem.Unauthenticated, "No valid token was presented.")
	}
	scope, hasScope := me.ScopeID()
	var scopePtr *int64
	if hasScope {
		scopePtr = &scope
	}
	return access.NewPrincipal(me.ID(), me.Name(), me.Kind(), me.Admin(), scopePtr, p.TokenExpiresAt()), nil
}

// SetTask fills the task member of a message of type task: the revision, or
// {id, revision, deleted: true} for a deleted task's final message (task-24).
// m has Task or Deleted; dst is *api.Message_Task or *api.DeliveredMessage_Task.
func SetTask(dst interface {
	FromTaskRevision(api.TaskRevision) error
	FromDeletedRevision(api.DeletedRevision) error
}, m messages.Message) error {
	if d := m.Deleted; d != nil {
		return dst.FromDeletedRevision(api.DeletedRevision{Id: d.ID, Revision: d.Revision, Deleted: true})
	}
	return dst.FromTaskRevision(TaskMember(*m.Task))
}

// TaskMember renders a task message's typed member from stored fields only
// (message-13). Optional members that are empty are absent (glossary-06).
func TaskMember(r messages.TaskRevision) api.TaskRevision {
	out := api.TaskRevision{
		Id: r.TaskID, Channel: r.ChannelID, Revision: r.Revision, Comment: r.Comment, Subject: r.Subject,
		Owner: r.OwnerID, Parent: r.ParentID, Priority: r.Priority, ReclaimedFrom: r.ReclaimedFrom,
		Deferred: r.Deferred, DeferredUntil: (*api.Time)(r.DeferredUntil),
		LeasedUntil: (*api.Time)(r.LeasedUntil), ReclaimedAt: (*api.Time)(r.ReclaimedAt),
		UpdatedAt: api.Time(r.UpdatedAt), UpdatedBy: r.UpdatedBy,
	}
	if r.Description != "" {
		out.Description = &r.Description
	}
	if r.Status != "" {
		s := api.TaskRevisionStatus(r.Status)
		out.Status = &s
	}
	if r.Rank != "" {
		out.Rank = &r.Rank
	}
	if len(r.Metadata) > 0 {
		m := api.Metadata(r.Metadata)
		out.Metadata = &m
	}
	if len(r.Context) > 0 {
		c := api.Context(r.Context)
		out.Context = &c
	}
	// Only {type, task}: a message never names another list (message-13).
	if len(r.References) > 0 {
		refs := make([]api.TaskReferenceStored, len(r.References))
		for i, ref := range r.References {
			refs[i] = api.TaskReferenceStored{Type: api.TaskReferenceStoredType(ref.Type), Task: ref.Target}
		}
		out.References = &refs
	}
	return out
}

// SetMemory is SetTask for a message of type memory (memory-05); dst is
// *api.Message_Memory or *api.DeliveredMessage_Memory.
func SetMemory(dst interface {
	FromMemoryRevision(api.MemoryRevision) error
	FromDeletedRevision(api.DeletedRevision) error
}, m messages.Message) error {
	if d := m.Deleted; d != nil {
		return dst.FromDeletedRevision(api.DeletedRevision{Id: d.ID, Revision: d.Revision, Deleted: true})
	}
	return dst.FromMemoryRevision(MemoryMember(*m.Memory))
}

// MemoryMember is TaskMember for a memory.
func MemoryMember(r messages.MemoryRevision) api.MemoryRevision {
	out := api.MemoryRevision{
		Id: r.MemoryID, Channel: r.ChannelID, Revision: r.Revision, Content: r.Content,
		CreatedAt: api.Time(r.CreatedAt), CreatedBy: r.CreatedBy, UpdatedAt: api.Time(r.UpdatedAt), UpdatedBy: r.UpdatedBy,
	}
	if r.Subject != "" {
		out.Subject = &r.Subject
	}
	if len(r.Tags) > 0 {
		out.Tags = &r.Tags
	}
	if len(r.Metadata) > 0 {
		m := api.Metadata(r.Metadata)
		out.Metadata = &m
	}
	if len(r.Context) > 0 {
		c := api.Context(r.Context)
		out.Context = &c
	}
	return out
}

// EventMember reads the typed member of an acl_change or notice message
// (message-13): one of the two results is set.
func EventMember(m messages.Message) (change *api.AclChange, notice *api.Notice, err error) {
	switch m.Type {
	case "acl_change":
		change = new(api.AclChange)
		err = json.Unmarshal([]byte(m.Detail), change)
	case "notice":
		notice = new(api.Notice)
		err = json.Unmarshal([]byte(m.Detail), notice)
	}
	return change, notice, err
}

// LogServeFailed warns that an answer's serves of the memories were not
// counted.
func LogServeFailed(ctx context.Context, d Deps, err error, memoryIDs ...int64) {
	if d.Log != nil {
		d.Log.LogAttrs(ctx, slog.LevelWarn, "memory serve not counted", slog.Any("memory_ids", memoryIDs),
			slog.String("error_class", d.DB.Class(err).String()), slog.String("request_id", middleware.RequestIDFrom(ctx)))
	}
}
