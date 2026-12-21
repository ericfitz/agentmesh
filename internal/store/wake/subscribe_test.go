package wake

import "testing"

// A concurrent publication is either included in the baseline or delivered
// on the event channel. The subscription must never miss it or replay it.
func TestSubscribeFromCurrent(t *testing.T) {
	p := &Poller{subs: make(map[chan Event]struct{})}
	for i := int64(1); i <= 100; i++ {
		e := Event{CommitOrder: i, Watch: 2 * i}
		done := make(chan struct{})
		go func() { p.publish(e); close(done) }()
		last, events, cancel := p.SubscribeFromCurrent()
		<-done
		select {
		case got := <-events:
			if got != e || last.CommitOrder != i-1 || last.Watch != 2*(i-1) {
				t.Fatalf("baseline=%v event=%v want %v", last, got, e)
			}
		default:
			if last != e {
				t.Fatalf("missed publication %v, baseline %v", e, last)
			}
		}
		cancel()
	}
	p.closeSubs()
	_, events, cancel := p.SubscribeFromCurrent()
	defer cancel()
	if _, ok := <-events; ok {
		t.Fatal("subscriber survived shutdown")
	}
}
