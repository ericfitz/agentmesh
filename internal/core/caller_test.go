package core

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/core/access"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/sqlite"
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

func TestSenderKind(t *testing.T) {
	slack := &bus.Origin{Source: "slack", SlackUser: "U1", SlackTS: "1.2", Email: "s@example.com"}
	human := WithCaller(context.Background(), Caller{Kind: "human", Email: "h@example.com"})
	agent := WithCaller(context.Background(), Caller{Kind: "agent"})
	apiH := &bus.Origin{Source: "api", Email: "h@example.com"}
	rows := []struct {
		name     string
		signer   bool
		ctx      context.Context
		row      store.IdentityKind
		slack    *bus.Origin
		wantKind store.IdentityKind
		want     *bus.Origin
	}{
		{"local mode keeps the row kind (agent)", false, human, store.IdentityAgent, nil, store.IdentityAgent, nil},
		{"local mode keeps the row kind (human)", false, agent, store.IdentityHuman, nil, store.IdentityHuman, nil},
		{"local mode drops a slack origin", false, context.Background(), store.IdentityAgent, slack, store.IdentityAgent, nil},
		{"slack origin is human", true, context.Background(), store.IdentityAgent, slack, store.IdentityHuman, slack},
		{"human claim, agent row: human", true, human, store.IdentityAgent, nil, store.IdentityHuman, apiH},
		{"human claim, human row: human", true, human, store.IdentityHuman, nil, store.IdentityHuman, apiH},
		{"agent claim, human row: agent", true, agent, store.IdentityHuman, nil, store.IdentityAgent, nil},
		{"no caller, human row: agent", true, context.Background(), store.IdentityHuman, nil, store.IdentityAgent, nil},
		{"unknown claim kind: agent", true, WithCaller(context.Background(), Caller{Kind: "robot"}), store.IdentityHuman, nil, store.IdentityAgent, nil},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			c := &Core{}
			if r.signer {
				c.signer = &fakeSigner{}
			}
			kind, origin := c.SenderKind(r.ctx, access.Principal{Name: "x", Kind: r.row}, r.slack)
			if kind != r.wantKind || !reflect.DeepEqual(origin, r.want) {
				t.Errorf("SenderKind = %q, %+v; want %q, %+v", kind, origin, r.wantKind, r.want)
			}
		})
	}
}

func TestNewRefusesHalfThePair(t *testing.T) {
	open := func(t *testing.T) store.Store {
		s, err := sqlite.Open(context.Background(), filepath.Join(t.TempDir(), "agentmesh.db"), sqlite.Options{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	if _, err := New(open(t), Defaults(), Options{Trust: numTrust{1}}); err == nil {
		t.Error("New accepted a Trust without a Signer")
	}
	if _, err := New(open(t), Defaults(), Options{Signer: &fakeSigner{}}); err == nil {
		t.Error("New accepted a Signer without a Trust")
	}
	if _, err := New(open(t), Defaults(), Options{Trust: numTrust{1}, Signer: &fakeSigner{}}); err != nil {
		t.Errorf("New refused the pair: %v", err)
	}
	if _, err := New(open(t), Defaults(), Options{}); err != nil {
		t.Errorf("New refused neither: %v", err)
	}
}
