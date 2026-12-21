package wire_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/wire"
)

// Build over no store composes the whole app: the computed implemented set,
// the token authenticator and start steps that pass the frozen-order check.
func TestBuild_NoStore(t *testing.T) {
	app, err := wire.Build(config.Config{Listen: "127.0.0.1:8420", InboxesEnabled: true, ChannelCreationOpen: true}, nil, slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatal(err)
	}
	want, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	if len(app.Implemented) != len(want) || !app.Implemented["getLiveness"] {
		t.Errorf("Implemented = %v, want %v", app.Implemented, want)
	}
	if !app.Implemented["watch"] || app.Stop == nil {
		t.Fatal("watch or its shutdown hook missing from Build")
	}
	app.Stop(t.Context())
	if app.Auth == nil {
		t.Error("no authenticator")
	}
	if err := wire.RunSteps(t.Context(), app.Steps); err != nil {
		t.Errorf("Build's steps: %v", err)
	}
	if len(app.Unsupported) != len(handlers.Unsupported()) {
		t.Errorf("Unsupported = %v", app.Unsupported)
	}
}

func TestSettingsOf(t *testing.T) {
	s := wire.SettingsOf(config.Config{InboxesEnabled: true, Registration: "enrollment", CatchupMaxMessages: 7, MaxSubscriptionsPerIdentity: 6, MaxSessionsPerIdentity: 13, RegistrationTokenGrace: 10 * time.Minute})
	if !s.Access.Inboxes() || s.Access.ChannelCreationOpen() || s.Registration != "enrollment" || s.CatchupMaxMessages != 7 || s.MaxSubscriptionsPerIdentity != 6 || s.MaxSessionsPerIdentity != 13 || s.RegistrationTokenGrace != 10*time.Minute {
		t.Errorf("%+v", s)
	}
}
