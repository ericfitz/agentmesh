package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/bus/remote"
	"github.com/ericfitz/agentmesh/internal/gen"
	"github.com/ericfitz/agentmesh/internal/profile"
	"github.com/ericfitz/agentmesh/internal/trust"
)

// discoverTimeout bounds the discover call of ensureTrust (spec 4.10).
const discoverTimeout = 10 * time.Second

// ensureTrust is what a process does once when it opens the Bus of a server
// profile (Ruling 24): Store.Check against the profile; unless o.NoDiscover,
// GET /v1/discover within 10 seconds, then Store.Accept and Store.Apply. Every
// refusal is a ResolveError (exit 2), except an unreachable server with no pin,
// which is the error of a call to it. The returned Store is the profile's trust
// directory whether or not it holds a pin; use wrapTrust to put the layer on a
// Bus.
func ensureTrust(ctx context.Context, o Options, r Resolved, plain *gen.ClientWithResponses) (trust.Store, error) {
	p := r.Profile
	st := trust.Store{Dir: trust.Dir(r.ConfigDir, p.Name)}
	exp := trust.Expect{Server: p.Server, RootThumbprint: p.RootThumbprint, Installation: p.Installation}
	say := notifier(o)
	log := loggerOf(o.Logger)

	if p.InsecureHTTP && insecureTransport(p.Server) {
		say("profile %s: insecure_http is on; the connection to %s is not protected", p.Name, p.Server)
	}

	_, pinned, err := st.Pinned()
	if err != nil {
		if !o.AcceptNewRoot {
			return st, resolveErr(fmt.Errorf("profile %q: %w", p.Name, err))
		}
		pinned = false // -accept-new-root completes an incomplete pin
	}
	var refused error // a Check failure only a successful discover under -accept-new-root can replace
	if pinned {
		if err := st.Check(exp); err != nil {
			if !replacesExpected(o, err) {
				return st, resolveErr(fmt.Errorf("profile %q: %w", p.Name, err))
			}
			refused = err
		}
	}
	if o.NoDiscover {
		return st, nil
	}

	b, err := discoverBundle(ctx, plain, p.Server)
	if err != nil {
		var nt *noTrustError
		if errors.As(err, &nt) {
			return st, resolveErr(err)
		}
		if refused != nil {
			// The held pin was refused and nothing could replace it: do not go on with it.
			return st, resolveErr(fmt.Errorf("profile %q: %w (discover at %s failed: %v)", p.Name, refused, p.Server, err))
		}
		if pinned {
			say("profile %s: discover at %s failed (%v); going on with the trust held for it", p.Name, p.Server, err)
			return st, nil
		}
		return st, fmt.Errorf("discover %s: %w", p.Server, err)
	}
	acc, err := st.Accept(b, exp, o.AcceptNewRoot)
	if err != nil {
		var me *trust.MismatchError
		if errors.As(err, &me) {
			log.Warn("root change refused", AttrShown, true, "profile", p.Name, "server", p.Server, "err", err.Error())
			return st, resolveErr(fmt.Errorf("profile %q: %w", p.Name, err))
		}
		return st, resolveErr(fmt.Errorf("profile %q: trust directory %s: %w", p.Name, st.Dir, err))
	}
	switch {
	case acc.Replaced:
		say("profile %s: replaced pinned root %s, installation %s, server %s, with root %s, installation %s, server %s",
			p.Name, acc.Old.Thumbprint, acc.Old.Installation, acc.Old.Server, acc.New.Thumbprint, acc.New.Installation, acc.New.Server)
		log.Warn("root replaced", AttrShown, true, "profile", p.Name, "old_root", acc.Old.Thumbprint, "old_installation", acc.Old.Installation, "old_server", acc.Old.Server,
			"new_root", acc.New.Thumbprint, "new_installation", acc.New.Installation, "new_server", acc.New.Server)
	case acc.First:
		say("pinned root %s, installation %s, for profile %s (%s)", acc.New.Thumbprint, acc.New.Installation, p.Name, p.Server)
		log.Info("root pinned", "profile", p.Name, "root", acc.New.Thumbprint, "installation", acc.New.Installation, "server", p.Server)
	}
	rep, err := st.Apply(b)
	if err != nil {
		return st, resolveErr(fmt.Errorf("profile %q: trust directory %s: %w", p.Name, st.Dir, err))
	}
	logApplied(log, p.Name, b)
	reportRefused(noticeOf(o), log, p.Name, rep)
	return st, nil
}

// replacesExpected is true when -accept-new-root lets a Check failure about the
// profile's expected root or installation, or about its server URL (section
// 4.10: the root-mismatch error), go on to Accept, which checks the
// expectation against the new root itself and replaces the pin. Without a
// discover call (NoDiscover) nothing could replace it, so the failure stands.
func replacesExpected(o Options, err error) bool {
	var me *trust.MismatchError
	return o.AcceptNewRoot && !o.NoDiscover && errors.As(err, &me) && (strings.HasPrefix(me.What, "expected ") || me.What == "server")
}

// noTrustError is a 200 discover answer without trust material (Decision 33),
// including a body that is not a discovery document.
type noTrustError struct{ server, why string }

func (e *noTrustError) Error() string {
	return "the server at " + e.server + " sent no trust material" + e.why
}

// discoverBundle is GET /v1/discover within discoverTimeout and its trust
// bundle. Any error that is not a *noTrustError is a failure to reach the
// server: a transport error or a status other than 200.
func discoverBundle(ctx context.Context, plain *gen.ClientWithResponses, server string) (trust.Bundle, error) {
	dctx, cancel := context.WithTimeout(ctx, discoverTimeout)
	defer cancel()
	// The status is checked before any decoding, so only a 200 can be a
	// missing-trust answer; an error status is a failure to reach the server
	// whatever its body says.
	resp, err := plain.Discover(dctx)
	if err != nil {
		return trust.Bundle{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return trust.Bundle{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var doc gen.Discovery
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&doc); err != nil {
		var syn *json.SyntaxError
		var typ *json.UnmarshalTypeError
		if errors.As(err, &syn) || errors.As(err, &typ) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return trust.Bundle{}, &noTrustError{server, " (the answer is not a discovery document)"}
		}
		return trust.Bundle{}, err
	}
	if doc.Trust == nil {
		return trust.Bundle{}, &noTrustError{server, ""}
	}
	return toTrustBundle(remote.FromGenTrustBundle(*doc.Trust)), nil
}

// insecureTransport is an http URL to a host that is not loopback.
func insecureTransport(server string) bool {
	u, err := url.Parse(server)
	return err == nil && u.Scheme == "http" && !profile.LoopbackHost(u.Hostname())
}

// AttrShown is the attribute of a trust record whose text the user already got
// on the notice (or as the returned error): a handler that also prints Warn
// records to stderr (the TUI's, before its screen is up) skips such a record,
// so the warning is printed once (issue #76 item 4).
const AttrShown = "shown"

func notifier(o Options) func(format string, a ...any) {
	return func(format string, a ...any) {
		if o.Notice != nil {
			o.Notice(fmt.Sprintf(format, a...))
		}
	}
}

// toTrustBundle converts a Bus bundle to the store's; the one place.
func toTrustBundle(b bus.TrustBundle) trust.Bundle {
	return trust.Bundle{
		TrustNumber:   b.TrustNumber,
		Intermediates: b.Intermediates,
		RootCRL:       b.RootCRL,
		LeafCRLs:      b.LeafCRLs,
		Root:          b.Root,
		Installation:  b.Installation,
	}
}

// noticeOf is o.Notice, or a function that says nothing.
func noticeOf(o Options) func(string) {
	if o.Notice != nil {
		return o.Notice
	}
	return func(string) {}
}

// reportRefused says each refused CRL once on the notice and once as a Warn
// record, with both numbers, and returns the lines joined ("" when none) for a
// receive answer's TrustWarning.
func reportRefused(say func(string), log *slog.Logger, profileName string, rep trust.Report) string {
	var lines []string
	for _, c := range rep.Refused {
		which := "root"
		if c.IssuerKey != "" {
			which = "leaf (issuer key " + c.IssuerKey + ")"
		}
		line := fmt.Sprintf("profile %s: the server's %s CRL number %d is below the held number %d; it was refused", profileName, which, c.Got, c.Held)
		say(line)
		log.Warn("CRL refused", AttrShown, true, "profile", profileName, "crl", which, "got", c.Got, "held", c.Held)
		lines = append(lines, line)
	}
	return strings.Join(lines, "; ")
}

// logApplied records a stored bundle: its trust number and what it carried.
func logApplied(log *slog.Logger, profileName string, b trust.Bundle) {
	log.Info("trust bundle applied", "profile", profileName, "trust_number", b.TrustNumber,
		"intermediates", len(b.Intermediates), "root_crl", len(b.RootCRL) > 0, "leaf_crls", len(b.LeafCRLs))
}

// loggerOf is l, or a logger that discards.
func loggerOf(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.New(slog.DiscardHandler)
}

// wrapTrust puts the layer on b for a server profile. With no pin (NoDiscover
// on a first run) the layer sends no number and applies nothing, and every
// human message it sees is dropped (Plan ruling 15).
func wrapTrust(b bus.Bus, st trust.Store, o Options, r Resolved, plain *gen.ClientWithResponses, sessionRules bool) bus.Bus {
	p := r.Profile
	lo := LayerOptions{
		Store: st, DataDir: r.DataDir, Profile: p.Name, Identity: r.Identity, SessionRules: sessionRules,
		Now: o.Now, Notice: noticeOf(o), Logger: o.Logger,
		Expect: trust.Expect{Server: p.Server, RootThumbprint: p.RootThumbprint, Installation: p.Installation},
	}
	if plain != nil {
		lo.Discover = func(ctx context.Context) (trust.Bundle, error) { return discoverBundle(ctx, plain, p.Server) }
	}
	return NewLayer(b, lo)
}

// LayerOptions build the layer outside Open (the Bus suite and the TUI's tests).
type LayerOptions struct {
	Store        trust.Store
	DataDir      string
	Profile      string
	Identity     string
	SessionRules bool                                            // false: a human sign-in, and the Bus suite (Plan ruling 14)
	Now          func() time.Time                                // nil: time.Now
	Discover     func(ctx context.Context) (trust.Bundle, error) // nil: no second try
	Notice       func(line string)
	Logger       *slog.Logger // nil: no records
	// Expect is what a discover answer must satisfy before it is stored; the
	// zero value expects the pinned server URL only.
	Expect trust.Expect
}

// NewLayer is the trust layer over inner: it keeps the trust store current and
// verifies every human message of receive, history and search (Decisions 33,
// 40, 44 and 45). A local profile gets none.
func NewLayer(inner bus.Bus, o LayerOptions) bus.Bus {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Notice == nil {
		o.Notice = func(string) {}
	}
	return &trustBus{
		Bus: inner, store: o.Store, log: loggerOf(o.Logger), dataDir: o.DataDir, profile: o.Profile, identity: o.Identity,
		sessionRules: o.SessionRules, now: o.Now, discover: o.Discover, notice: o.Notice, exp: o.Expect,
	}
}

// trustBus is the layer under the Bus. It embeds the inner Bus and replaces
// Open, Receive, Watch, History and Search: the first three send the trust
// number the store holds, open and receive store the bundle they get, and
// receive, history and search verify human messages (verify.go).
type trustBus struct {
	bus.Bus
	store        trust.Store
	dataDir      string
	profile      string
	identity     string
	sessionRules bool
	now          func() time.Time
	notice       func(string)
	log          *slog.Logger
	exp          trust.Expect
	// discover is the unauthenticated discover call; nil: no refresh.
	discover func(ctx context.Context) (trust.Bundle, error)

	mu sync.Mutex
	// wakeNumber, when set, is the server number of a trust wake whose refresh
	// failed. Watch sends it instead of the stored number, so the server does
	// not wake the watch again at once; the stored number never changes
	// because of it, and a stored bundle clears it. failedNumber is the server
	// number whose failure was already said once.
	wakeNumber   *int64
	failedNumber *int64
}

// number is the held trust number, or nil before any bundle was applied.
func (b *trustBus) number() (*int64, error) {
	n, ok, err := b.store.TrustNumber()
	if err != nil {
		return nil, fmt.Errorf("profile %q: trust directory %s: %w", b.profile, b.store.Dir, err)
	}
	if !ok {
		return nil, nil
	}
	return &n, nil
}

// expect is the expectation a discover answer is checked against: the layer's
// own, with the pinned server URL when it names none.
func (b *trustBus) expect(pin trust.Pin) trust.Expect {
	e := b.exp
	if e.Server == "" {
		e.Server = pin.Server
	}
	return e
}

// apply stores a returned bundle and returns the line for a refused CRL ("" when
// none). With no pin nothing is stored. A failure is a notice and a log line,
// not an error: the call's own answer (a session, a delivered batch) must reach
// the caller, and the next call brings the bundle again because the number held
// still differs.
func (b *trustBus) apply(tb *bus.TrustBundle) string {
	if tb == nil {
		return ""
	}
	if _, ok, err := b.store.Pinned(); err != nil || !ok {
		return ""
	}
	rep, err := b.store.Apply(toTrustBundle(*tb))
	if err != nil {
		line := fmt.Sprintf("profile %s: storing the trust bundle in %s failed: %v", b.profile, b.store.Dir, err)
		b.notice(line)
		b.log.Warn("storing the trust bundle failed", AttrShown, true, "profile", b.profile, "dir", b.store.Dir, "err", err.Error())
		return ""
	}
	b.clearWake()
	logApplied(b.log, b.profile, toTrustBundle(*tb))
	return reportRefused(b.notice, b.log, b.profile, rep)
}

func (b *trustBus) clearWake() {
	b.mu.Lock()
	b.wakeNumber, b.failedNumber = nil, nil
	b.mu.Unlock()
}

func (b *trustBus) Open(ctx context.Context, in bus.OpenSessionInput) (bus.Session, error) {
	n, err := b.number()
	if err != nil {
		return bus.Session{}, err
	}
	in.TrustNumber = n
	s, err := b.Bus.Open(ctx, in)
	if err != nil {
		return s, err
	}
	b.apply(s.Trust)
	return s, nil
}

func (b *trustBus) Receive(ctx context.Context, in bus.ReceiveInput) (bus.ReceiveResult, error) {
	n, err := b.number()
	if err != nil {
		return bus.ReceiveResult{}, err
	}
	in.TrustNumber = n
	r, err := b.Bus.Receive(ctx, in)
	if err != nil {
		return r, err
	}
	warn := b.apply(r.Trust)
	r.Dropped = nil // this layer makes the drops of this answer, none carry over
	if len(r.Messages) > 0 || (b.sessionRules && r.Batch != "") {
		ms, verified, w, err := b.verify(ctx, r.Messages)
		if err != nil {
			return bus.ReceiveResult{}, err
		}
		if b.sessionRules {
			if ms, err = b.applySession(in.Session, r.Batch, r.Messages, ms, verified); err != nil {
				return bus.ReceiveResult{}, err
			}
		}
		r.Messages, r.Dropped = bus.SplitDropped(ms)
		warn = joinWarnings(warn, w)
	}
	r.TrustWarning = warn
	return r, nil
}

// Watch sends the held number. A wake for a number that differs carries no
// bundle (count 0); a process that only watches (a parked wait, the watch loop)
// would send the same stale number again and be woken at once, so the layer
// brings the bundle itself from discover and stores it before it returns the
// wake: the next Watch sends the new number. When that refresh fails, the next
// Watch sends the wake's number instead (in memory only), so the failure does
// not turn into a request loop; a bundle stored later takes over again.
func (b *trustBus) Watch(ctx context.Context, in bus.WatchInput) (bus.WatchResult, error) {
	n, err := b.number()
	if err != nil {
		return bus.WatchResult{}, err
	}
	b.mu.Lock()
	if b.wakeNumber != nil {
		w := *b.wakeNumber
		n = &w
	}
	b.mu.Unlock()
	in.TrustNumber = n
	r, err := b.Bus.Watch(ctx, in)
	if err != nil || !r.Woke || r.Count != 0 || r.TrustNumber == nil || (n != nil && *n == *r.TrustNumber) || b.discover == nil {
		return r, err
	}
	if _, ok, err := b.store.Pinned(); err != nil || !ok {
		return r, nil
	}
	if !b.refresh(ctx, *r.TrustNumber) {
		w := *r.TrustNumber
		b.mu.Lock()
		b.wakeNumber = &w
		b.mu.Unlock()
	}
	return r, nil
}

// refresh is the discover half of a trust wake for the server number num; it
// reports whether the bundle stored is the one the wake was for (a bundle of
// another number is stored all the same, but counts as a failure). A failure is a notice and a Warn
// record once per server number, never an error: the wake itself must reach the
// caller.
func (b *trustBus) refresh(ctx context.Context, num int64) bool {
	fail := func(format string, a ...any) bool {
		b.mu.Lock()
		again := b.failedNumber != nil && *b.failedNumber == num
		b.failedNumber = &num
		b.mu.Unlock()
		if !again {
			line := fmt.Sprintf("profile %s: after a trust wake, "+format, append([]any{b.profile}, a...)...)
			b.notice(line)
			b.log.Warn("trust wake refresh failed", AttrShown, true, "profile", b.profile, "err", fmt.Sprintf(format, a...))
		}
		return false
	}
	bundle, _, err := b.discoverAndStore(ctx)
	if err != nil {
		var se *storeError
		if errors.As(err, &se) {
			return fail("%s", se.msg)
		}
		return fail("discover at %s failed: %v", b.exp.Server, err)
	}
	if bundle.TrustNumber != num {
		// Two replicas answer different numbers: discover came from one that
		// is behind (or ahead of) the one that woke the watch. The bundle is
		// stored, but sending its number would wake the watch again at once,
		// so the wake's number is remembered as after a failed refresh.
		return fail("the discover answer carries trust number %d, not the wake's %d (replicas disagree)", bundle.TrustNumber, num)
	}
	return true
}

// storeError is a discover answer that was refused or could not be stored.
type storeError struct{ msg string }

func (e *storeError) Error() string { return e.msg }

// discoverAndStore calls Discover once, puts the answer through Accept (which
// never replaces the pin) and Apply, and returns the bundle and the line for a
// refused CRL. It is the one path for a trust wake and for a lagging message.
func (b *trustBus) discoverAndStore(ctx context.Context) (trust.Bundle, string, error) {
	if b.discover == nil {
		return trust.Bundle{}, "", errors.New("no discover call")
	}
	pin, ok, err := b.store.Pinned()
	if err != nil || !ok {
		return trust.Bundle{}, "", errors.New("no pin")
	}
	bundle, err := b.discover(ctx)
	if err != nil {
		return trust.Bundle{}, "", err
	}
	if _, err := b.store.Accept(bundle, b.expect(pin), false); err != nil {
		return trust.Bundle{}, "", &storeError{fmt.Sprintf("the discover answer was refused: %v", err)}
	}
	rep, err := b.store.Apply(bundle)
	if err != nil {
		return trust.Bundle{}, "", &storeError{fmt.Sprintf("storing the trust bundle in %s failed: %v", b.store.Dir, err)}
	}
	b.clearWake()
	logApplied(b.log, b.profile, bundle)
	return bundle, reportRefused(b.notice, b.log, b.profile, rep), nil
}
