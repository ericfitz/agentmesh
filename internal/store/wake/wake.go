// Package wake is the wake poller: a loop that reads both counters on a
// connection of its own, every interval, and tells its subscribers when
// either value changed.
//
// Retries (controller ruling, a departure from the brief's "retried at the
// next tick"): after a failed poll (a failed connect or a failed read) the
// first retry comes at the next tick; later consecutive failures back off
// exponentially with jitter, up to MaxBackoff, skipping ticks meanwhile. The
// count resets on a successful read, not a successful connect. This slows
// repeated logins (the session cap). A refused login (a rotated password, a
// locked account) waits loginRefusedDelay; requests still log in, so this does
// not prevent a lockout.
//
// The bound (delivery-32..35): a commit just after a poll is seen one
// interval plus one query later, then waits out the 2-second merge window
// before its answer is written. At MaxInterval that is 500 + 250 + 2000 =
// 2750 ms of the 3 seconds from commit to answer.
package wake

import (
	"context"
	crand "crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/counters"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// The poller's bounds.
const (
	// DefaultInterval is the time between polls when none is configured.
	DefaultInterval = 250 * time.Millisecond
	// MaxInterval is the longest interval Start accepts.
	MaxInterval = 500 * time.Millisecond
	// QueryTimeout bounds each poll's read, except the first read on a new
	// session, which ConnectTimeout bounds.
	QueryTimeout = 250 * time.Millisecond
	// ConnectTimeout bounds taking the poller's connection (dial, TLS,
	// login and session setup), apart from QueryTimeout: a new mTLS session
	// can take longer than a query, and a bound that cut it would loop
	// through connect and cancel forever.
	ConnectTimeout = 10 * time.Second
	// OutageRepeat is how often the warning of a lasting outage is logged
	// again, with the number of failed polls and the outage's age.
	OutageRepeat = 60 * time.Second
	// MaxBackoff caps the wait between retries after consecutive failed polls.
	MaxBackoff = 2 * time.Second
	// loginRefusedDelay is the wait after a refused login, so the poller does
	// not lock the account (Oracle's default profile locks after 10 failures).
	// shortcut: a fixed delay, so polling resumes up to this long after an
	// operator's fix; make it a setting if that is too slow.
	loginRefusedDelay = 5 * time.Minute
)

// Event is both counters' values after a change.
type Event struct {
	CommitOrder, Watch int64
}

// Test hooks: connectHook runs under the connect bound before each
// connection is taken; pollHook runs at the start of each poll; readHook
// runs under the read's bound before the read, and an error it returns is
// the read's.
var (
	connectHook func(ctx context.Context) error
	pollHook    func(ctx context.Context)
	readHook    func(ctx context.Context) error
)

// outageRepeat is OutageRepeat; a test shortens it (export_test.go).
var outageRepeat = OutageRepeat

// Poller polls the counters. Its goroutine stops on Stop or when Start's
// context ends; either closes every subscription.
type Poller struct {
	db       *store.DB
	interval time.Duration
	log      *slog.Logger
	cancel   context.CancelFunc
	done     chan struct{}

	// Used by the poller's goroutine only (and by Start before it runs).
	conn     *sql.Conn
	fresh    bool // no read has run on conn yet
	outage   bool
	fails    int       // consecutive failed polls
	outageAt time.Time // when the outage began (its first failed poll)
	warnAt   time.Time // when the outage was last logged
	lastErr  error     // the latest failed poll's error, for the repeated line
	retryAt  time.Time // no poll before it while backing off

	mu     sync.Mutex
	last   Event // published baseline, protected by mu
	subs   map[chan Event]struct{}
	closed bool
}

// Start checks interval (above zero, at most MaxInterval), opens a pool of
// its own on cfg capped at one connection, takes the connection and reads
// the counters once (the values later events are compared with), and starts
// polling. A nil log discards.
func Start(ctx context.Context, cfg store.Config, interval time.Duration, log *slog.Logger) (*Poller, error) {
	if interval < time.Millisecond || interval > MaxInterval {
		return nil, errors.New("wake: wake_poll_interval_milliseconds must be from 1 to " +
			strconv.FormatInt(MaxInterval.Milliseconds(), 10))
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
	db, err := store.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	p := &Poller{db: db, interval: interval, log: log, done: make(chan struct{}), subs: map[chan Event]struct{}{}}
	if err := p.connect(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	first, err := p.read(ctx)
	if err != nil {
		p.closeConn(true)
		_ = db.Close()
		return nil, err
	}
	p.last = first
	rctx, cancel := context.WithCancel(ctx)
	p.cancel = cancel
	stopAfter := context.AfterFunc(rctx, p.closeSubs)
	go p.run(rctx, stopAfter)
	return p, nil
}

// Subscribe returns a channel of events and a function that ends the
// subscription (and closes the channel). The channel holds one event: a
// subscriber that has not read it gets the latest values when it does, and
// never blocks the poller or other subscribers. After Stop the channel is
// closed.
func (p *Poller) Subscribe() (events <-chan Event, cancel func()) {
	_, events, cancel = p.SubscribeFromCurrent()
	return events, cancel
}

// SubscribeFromCurrent returns the most recent published counters along
// with a subscription to subsequent changes. Register and snapshot under
// the same mutex so no publication can fall between the two.
func (p *Poller) SubscribeFromCurrent() (last Event, events <-chan Event, cancel func()) {
	ch := make(chan Event, 1)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		close(ch)
		return p.last, ch, func() {}
	}
	p.subs[ch] = struct{}{}
	return p.last, ch, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if _, ok := p.subs[ch]; ok {
			delete(p.subs, ch)
			close(ch)
		}
	}
}

// Stop stops the poller, closes every subscription immediately and waits for
// its goroutine, which closes the connection and the pool. It may be called
// again. A read in flight ends at once, or store.AbortGrace later on a silent peer;
// a connect in flight is waited for (at most ConnectTimeout).
func (p *Poller) Stop() {
	_ = p.StopContext(context.Background())
}

// StopContext stops the poller, closes every subscription immediately and waits
// for its goroutine to finish or for ctx to end. If ctx ends while a connect or
// frozen read is still unwinding, StopContext returns ctx.Err(); the goroutine
// finishes closing its connection and pool once the driver call returns (never
// canceling a go-ora connect mid-flight).
func (p *Poller) StopContext(ctx context.Context) error {
	p.cancel()
	p.closeSubs()
	select {
	case <-p.done:
		return nil
	default:
	}
	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Poller) run(ctx context.Context, stopAfter func() bool) {
	defer close(p.done)
	defer p.shutdown()
	defer stopAfter()
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		p.poll(ctx)
		// A tick that came while the poll ran is skipped, not queued.
		select {
		case <-t.C:
		default:
		}
	}
}

func (p *Poller) closeSubs() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	for ch := range p.subs {
		close(ch)
	}
	clear(p.subs)
}

func (p *Poller) shutdown() {
	p.closeSubs()
	p.closeConn(false)
	_ = p.db.Close()
}

// poll reads the counters, taking a new connection first when the last was
// discarded, and publishes a change. The first failure of an outage is logged
// at once and a lasting outage again every outageRepeat; the retry follows the
// backoff in the package doc.
func (p *Poller) poll(ctx context.Context) {
	p.repeatOutage(ctx)
	if !p.retryAt.IsZero() && time.Now().Before(p.retryAt) {
		return
	}
	if pollHook != nil {
		pollHook(ctx)
	}
	if ctx.Err() != nil {
		return // stopping: no login and no query
	}
	if p.conn == nil {
		if err := p.connect(ctx); err != nil {
			p.fail(ctx, err)
			return
		}
		if ctx.Err() != nil {
			return
		}
	}
	e, err := p.read(ctx)
	if err != nil {
		p.fail(ctx, err)
		return
	}
	if p.outage {
		p.log.Info("wake: poll recovered",
			"failed_polls", p.fails,
			"outage_age_milliseconds", time.Since(p.outageAt).Milliseconds())
		p.outage, p.lastErr = false, nil
	}
	p.fails, p.retryAt = 0, time.Time{}
	p.publish(e)
}

// connect takes the pool's one connection under ConnectTimeout
// (database/sql dials under the context of whatever asks for the connection,
// so a query's bound would cut the dial too).
func (p *Poller) connect(ctx context.Context) error {
	// Not cut by Stop: go-ora v2.9.0 races with itself (a data race in its
	// own Session) when a connect's context ends mid-connect. A Stop that
	// arrives during a connect waits for it (at most ConnectTimeout); the
	// poll then returns without a read.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ConnectTimeout)
	defer cancel()
	if connectHook != nil {
		if err := connectHook(cctx); err != nil {
			return err
		}
	}
	conn, err := p.db.SQL().Conn(cctx)
	if err != nil {
		return p.db.Describe("wake: connect", err)
	}
	p.conn, p.fresh = conn, true
	return nil
}

// read runs counters.Read on the connection under QueryTimeout, or under
// ConnectTimeout for the first read on a new session (it can be slower: a
// hard parse on the ADB), so a slow first read is not discarded and redialed
// in a loop. A read that outlasts its ended context (the timeout or Stop) by
// store.AbortGrace is ended by the session's own guard (oraSession.guard in
// the store package), which closes the sockets and fails the read with a
// timeout-class lost-connection error; the poller sets no timer of its own,
// because a second timer could close the sockets first and hide the guard's
// log line and error. The session is discarded whenever the read's context
// ended, whatever the read returned, and after a lost connection or a closed
// conn: an interrupted session is never reused (a pinned conn skips
// ResetSession).
func (p *Poller) read(ctx context.Context) (Event, error) {
	bound := QueryTimeout
	if p.fresh {
		bound, p.fresh = ConnectTimeout, false
	}
	qctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	var c, w int64
	var err error
	if readHook != nil {
		err = readHook(qctx)
	}
	if err == nil {
		c, w, err = counters.Read(qctx, p.conn, p.db.Dialect())
	}
	interrupted := qctx.Err() != nil
	if interrupted || (err != nil && (errors.Is(err, sql.ErrConnDone) || p.db.Class(err) == dialect.LostConnection)) {
		p.closeConn(true)
	}
	if err != nil {
		return Event{}, err
	}
	return Event{CommitOrder: c, Watch: w}, nil
}

// closeConn gives the connection back; a lost or interrupted one is
// discarded (database/sql closes a connection whose Raw callback returns
// driver.ErrBadConn) so the next connect dials a new session. Raw can race
// database/sql's own release after an ended context and panic on a double
// release; the panic is recovered (as store.discard does).
func (p *Poller) closeConn(discard bool) {
	if p.conn == nil {
		return
	}
	if discard {
		func() {
			defer func() { _ = recover() }()
			_ = p.conn.Raw(func(any) error { return driver.ErrBadConn })
		}()
	}
	_ = p.conn.Close()
	p.conn = nil
}

// fail counts a failed poll and sets the backoff, and logs the first failure
// of an outage with the error's class only (never a store error's text),
// unless the poller is stopping. A lasting outage is logged again every
// outageRepeat (repeatOutage).
func (p *Poller) fail(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	p.fails++
	if p.db.Class(err) == dialect.LoginRefused {
		p.retryAt = time.Now().Add(loginRefusedDelay)
	} else if p.fails > 1 {
		d := min(MaxBackoff, p.interval<<min(p.fails-1, 16))
		d = d/2 + jitter(d/2)
		p.retryAt = time.Now().Add(d)
	}
	p.lastErr = err
	if p.outage {
		return
	}
	p.outage, p.outageAt = true, time.Now()
	p.warnOutage()
}

// repeatOutage logs a lasting outage again once outageRepeat has passed since
// the last line. It runs on every tick, so a long backoff between polls does
// not delay it.
func (p *Poller) repeatOutage(ctx context.Context) {
	if !p.outage || ctx.Err() != nil || time.Since(p.warnAt) < outageRepeat {
		return
	}
	p.warnOutage()
}

// warnOutage logs the outage: the latest error's class only (never a store
// error's text), the number of consecutive failed polls and the outage's age.
func (p *Poller) warnOutage() {
	p.warnAt = time.Now()
	p.log.Warn("wake: poll failed",
		"class", p.db.Class(p.lastErr).String(),
		"timeout", timedOut(p.lastErr),
		"failed_polls", p.fails,
		"outage_age_milliseconds", time.Since(p.outageAt).Milliseconds())
}

// publish hands e to every subscriber without blocking: a full channel's
// stale event is replaced by e.
func (p *Poller) publish(e Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || e == p.last {
		return
	}
	p.last = e
	for ch := range p.subs {
		select {
		case ch <- e:
			continue
		default:
		}
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- e:
		default:
		}
	}
}

// jitter returns a duration in [0, n].
func jitter(n time.Duration) time.Duration {
	if n <= 0 {
		return 0
	}
	var b [8]byte
	_, _ = crand.Read(b[:])
	return time.Duration(binary.LittleEndian.Uint64(b[:]) % uint64(n+1)) //nolint:gosec // n is positive and small
}

// timedOut reports whether err is a timeout: a deadline, or a network error
// that says so (the store's abort of a call past its grace).
func timedOut(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}
