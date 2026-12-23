package wire_test

import (
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/wire"
)

// holds reports whether any value reachable from v (unexported fields
// included) has type t. Functions and channels are not followed.
func holds(v reflect.Value, t reflect.Type, seen map[uintptr]bool) bool {
	if !v.IsValid() {
		return false
	}
	if v.Type() == t {
		return true
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return false
		}
		if v.Kind() == reflect.Pointer {
			if seen[v.Pointer()] {
				return false
			}
			seen[v.Pointer()] = true
		}
		return holds(v.Elem(), t, seen)
	case reflect.Struct:
		for i := range v.NumField() {
			if holds(v.Field(i), t, seen) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if holds(v.Index(i), t, seen) {
				return true
			}
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			if holds(v.MapIndex(k), t, seen) {
				return true
			}
		}
	}
	return false
}

// Nothing is left unwired: Build's app holds neither placeholder port and
// implements exactly the slice's 26 operations and getLiveness. That
// handlers.Unsupported() covers the ledger's seventeen list inputs is
// TestRule_api_13_LedgerMatches.
func TestWire_NothingUnwired(t *testing.T) {
	app, err := wire.Build(config.Config{Listen: "127.0.0.1:8420", InboxesEnabled: true, ChannelCreationOpen: true}, nil, slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Stop(t.Context())
	for _, placeholder := range []any{ports.NoSessions{}, ports.NoIdempotency{}} {
		if holds(reflect.ValueOf(app), reflect.TypeOf(placeholder), map[uintptr]bool{}) {
			t.Errorf("the App holds %T", placeholder)
		}
	}
	want := []string{
		"createIdentity", "whoami", "listIdentities",
		"createEnrollmentToken", "listEnrollmentTokens", "revokeEnrollmentToken",
		"getAuthorizationServerMetadata", "getInfo", "registerClient", "issueToken",
		"updateClient", "revokeToken", "resetCredential", "retireIdentity",
		"createChannel", "getChannel", "listChannels", "sendMessage", "getHistory",
		"subscribe", "unsubscribe", "openSession", "closeSession", "touchSession",
		"receive", "watch", "getLiveness",
	}
	got := slices.Sorted(maps.Keys(app.Implemented))
	if slices.Sort(want); !slices.Equal(got, want) {
		t.Errorf("Implemented = %v, want %v", got, want)
	}
}
