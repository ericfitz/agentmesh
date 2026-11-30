package core

import (
	"context"
	"testing"
)

func TestCallerRoundTrip(t *testing.T) {
	if got := CallerFrom(context.Background()); got != (Caller{}) {
		t.Fatalf("a context without a caller gave %+v", got)
	}
	want := Caller{Kind: "human", Email: "dana@example.com"}
	if got := CallerFrom(WithCaller(context.Background(), want)); got != want {
		t.Fatalf("round trip: %+v", got)
	}
}
