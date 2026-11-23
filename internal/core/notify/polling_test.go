package notify

import (
	"testing"
	"time"
)

func TestPollingTicksAndIgnoresPublish(t *testing.T) {
	p := NewPolling(10 * time.Millisecond)
	ch, cancel := p.Subscribe()
	defer cancel()

	// Out-of-band publishes add nothing: the only hints are ticks, all zero
	// (every published hint here is non-zero, so one leaking through fails).
	for i := 0; i < 50; i++ {
		p.Publish(Hint{ChannelID: 7, Seq: int64(i + 1)})
	}
	// Wait for three ticks, not a fixed window: a coarse timer (Windows VMs)
	// can deliver only two in 100ms. The deadline only bounds a hang.
	deadline := time.After(5 * time.Second)
	for n := 0; n < 3; n++ {
		select {
		case h := <-ch:
			if h != (Hint{}) {
				t.Fatalf("polling delivered %+v, want the zero hint", h)
			}
		case <-deadline:
			t.Fatalf("only %d ticks in 5s at a 10ms interval", n)
		}
	}
}

func TestPollingCancelStopsTicks(t *testing.T) {
	p := NewPolling(5 * time.Millisecond)
	ch, cancel := p.Subscribe()
	cancel()
	cancel() // idempotent
	time.Sleep(30 * time.Millisecond)
	// Drain a possibly buffered tick, then nothing more may arrive.
	select {
	case <-ch:
	default:
	}
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("tick after cancel")
		}
	case <-time.After(30 * time.Millisecond):
	}
}

func TestPollingRejectsNonPositiveInterval(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("NewPolling(0) must panic")
		}
	}()
	NewPolling(0)
}
