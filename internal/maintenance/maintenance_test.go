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
	takes    chan take
	answers  chan answer
	ran      chan struct{}
	results  chan error
	released chan string
}

func (f *fake) TakeLease(ctx context.Context, holder string, ttl time.Duration) (bool, error) {
	select {
	case f.takes <- take{holder, ttl}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	a := <-f.answers
	return a.held, a.err
}

func (f *fake) ReleaseLease(ctx context.Context, holder string) error {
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

// start runs the loop until the test calls stop, which waits for it.
func start(t *testing.T) (f *fake, log *bytes.Buffer, stop func()) {
	t.Helper()
	f = &fake{make(chan take), make(chan answer), make(chan struct{}), make(chan error), make(chan string, 1)}
	log = &bytes.Buffer{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, f, time.Millisecond, f.pass, slog.New(slog.NewTextHandler(log, nil)))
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
	case <-time.After(20 * time.Millisecond):
	}
	f.results <- errors.New("pass failed")
	f.next(t, answer{held: true})
	<-f.ran
	f.results <- nil
	last := f.next(t, answer{})
	stop()
	if first.holder == "" || first != last || first.ttl != 3*time.Millisecond {
		t.Errorf("takes %+v and %+v", first, last)
	}
	if got := <-f.released; got != first.holder {
		t.Errorf("released %q, want %q", got, first.holder)
	}
	out := log.String()
	if strings.Count(out, "level=WARN") != 2 || !strings.Contains(out, "take failed") || !strings.Contains(out, "pass failed") {
		t.Errorf("log: %s", out)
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
