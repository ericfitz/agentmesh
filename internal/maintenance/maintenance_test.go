package maintenance

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

type take struct {
	holder string
	ttl    time.Duration
}

type answer struct {
	held bool
	err  error
}

// fake drives the loop one tick at a time: each take is sent on takes and
// waits for its answer, and each pass is sent on ran and waits for its result.
type fake struct {
	takes        chan take
	answers      chan answer
	ran          chan struct{}
	results      chan error
	released     chan string
	panicTake    bool
	panicRelease bool
}

func (f *fake) TakeLease(ctx context.Context, holder string, ttl time.Duration) (bool, error) {
	if f.panicTake {
		f.panicTake = false
		panic("secret take payload")
	}
	select {
	case f.takes <- take{holder, ttl}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	a := <-f.answers
	return a.held, a.err
}

func (f *fake) ReleaseLease(ctx context.Context, holder string) error {
	if f.panicRelease {
		panic("secret release payload")
	}
	f.released <- holder
	return ctx.Err() // its own context has not ended
}

func (f *fake) pass(ctx context.Context) error {
	f.ran <- struct{}{}
	select {
	case err := <-f.results:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// testInterval leaves a pass, which has three of them, room for the test's
// steps.
const testInterval = 100 * time.Millisecond

// start runs the loop until the test calls stop, which waits for it.
func start(t *testing.T) (f *fake, log *bytes.Buffer, stop func()) {
	t.Helper()
	f = &fake{
		takes: make(chan take), answers: make(chan answer),
		ran: make(chan struct{}), results: make(chan error), released: make(chan string, 1),
	}
	log = &bytes.Buffer{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, f, testInterval, f.pass, slog.New(slog.NewTextHandler(log, nil)))
	}()
	return f, log, func() { cancel(); <-done }
}

// next answers the next take; no pass may start before it.
func (f *fake) next(t *testing.T, a answer) take {
	t.Helper()
	select {
	case got := <-f.takes:
		f.answers <- a
		return got
	case <-f.ran:
		t.Fatal("a pass ran without the lease")
	case <-time.After(10 * time.Second):
		t.Fatal("no tick")
	}
	return take{}
}

func TestRun(t *testing.T) {
	f, log, stop := start(t)
	first := f.next(t, answer{})
	f.next(t, answer{true, errors.New("take failed")})
	f.next(t, answer{held: true})
	<-f.ran
	select {
	case <-f.takes:
		t.Fatal("a tick while a pass runs")
	case <-time.After(testInterval + testInterval/2):
	}
	f.results <- errors.New("pass failed")
	f.next(t, answer{held: true})
	<-f.ran
	f.results <- errors.Join(errors.Join(errors.New("list 1"), errors.New("list 2")), errors.New("channel 3"))
	f.next(t, answer{held: true})
	<-f.ran
	f.results <- nil
	last := f.next(t, answer{})
	stop()
	if first.holder == "" || first != last || first.ttl != 3*testInterval {
		t.Errorf("takes %+v and %+v", first, last)
	}
	if got := <-f.released; got != first.holder {
		t.Errorf("released %q, want %q", got, first.holder)
	}
	out := log.String()
	for _, each := range []string{`error="list 1"`, `error="list 2"`, `error="channel 3"`} {
		if !strings.Contains(out, each) {
			t.Errorf("no line of its own for %s: %s", each, out)
		}
	}
	if strings.Count(out, "level=WARN") != 5 || !strings.Contains(out, "take failed") || !strings.Contains(out, "pass failed") {
		t.Errorf("log: %s", out)
	}
}

// A pass that outlives its lease would run beside another replica's.
func TestRun_PassEndsWithLease(t *testing.T) {
	f := &fake{takes: make(chan take), answers: make(chan answer), released: make(chan string, 1)}
	left := make(chan time.Duration, 1)
	ended := make(chan error, 1)
	pass := func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !ok {
			left <- 0
			return nil
		}
		left <- time.Until(deadline)
		<-ctx.Done()
		ended <- ctx.Err()
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, f, testInterval, pass, slog.New(slog.DiscardHandler))
	}()
	defer func() { cancel(); <-done }()
	f.next(t, answer{held: true})
	if d := <-left; d <= 0 || d > 3*testInterval {
		t.Fatalf("the pass has %v, want at most the lease of %v", d, 3*testInterval)
	}
	if err := <-ended; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the pass ended with %v", err)
	}
}

func TestRun_EndsDuringPass(t *testing.T) {
	f, log, stop := start(t)
	first := f.next(t, answer{held: true})
	<-f.ran
	stop()
	if got := <-f.released; got != first.holder {
		t.Errorf("released %q, want %q", got, first.holder)
	}
	if log.Len() != 0 {
		t.Errorf("log: %s", log.String())
	}
}

func TestRun_RecoversPanic(t *testing.T) {
	f := &fake{
		takes: make(chan take), answers: make(chan answer),
		ran: make(chan struct{}), results: make(chan error), released: make(chan string, 1),
		panicTake: true,
	}
	var log bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	panicked := false
	pass := func(ctx context.Context) error {
		if !panicked {
			panicked = true
			panic("secret pass payload")
		}
		return f.pass(ctx)
	}
	go func() {
		defer close(done)
		Run(ctx, f, time.Millisecond, pass, slog.New(slog.NewTextHandler(&log, nil)))
	}()

	// First tick panics in TakeLease; second tick runs pass, which panics;
	// third tick runs pass normally, proving the loop stayed alive.
	first := f.next(t, answer{held: true})
	second := f.next(t, answer{held: true})
	<-f.ran
	f.results <- nil
	cancel()
	<-done

	if first.holder == "" || first != second {
		t.Errorf("takes %+v and %+v", first, second)
	}
	if got := <-f.released; got != first.holder {
		t.Errorf("released %q, want %q", got, first.holder)
	}
	out := log.String()
	if strings.Count(out, "level=ERROR") != 2 || strings.Count(out, `msg="maintenance panic"`) != 2 || strings.Count(out, "panic_type=string") != 2 {
		t.Errorf("log: %s", out)
	}
	if strings.Contains(out, "secret") {
		t.Errorf("log leaked panic value: %s", out)
	}

	// A panic in ReleaseLease is also recovered during shutdown.
	log.Reset()
	rctx, rcancel := context.WithCancel(t.Context())
	rcancel()
	Run(rctx, &fake{panicRelease: true}, time.Millisecond, func(context.Context) error { return nil }, slog.New(slog.NewTextHandler(&log, nil)))
	if out := log.String(); strings.Count(out, "level=ERROR") != 1 || strings.Count(out, `msg="maintenance panic"`) != 1 || strings.Count(out, "panic_type=string") != 1 || strings.Contains(out, "secret") {
		t.Errorf("release panic log: %s", out)
	}
}
