package main

import (
	"log/slog"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/handlers/chat"
	"github.com/ericfitz/agentmesh/internal/handlers/delivery"
	"github.com/ericfitz/agentmesh/internal/handlers/identity"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
	"github.com/ericfitz/agentmesh/internal/wire"
)

// settingsOf is the handlers' view of cfg.
func settingsOf(cfg config.Config) kit.Settings {
	return kit.Settings{
		Access:               access.Settings{Inboxes: cfg.InboxesEnabled, ChannelCreationOpen: cfg.ChannelCreationOpen},
		Registration:         cfg.Registration,
		AgentTokenLifetime:   cfg.AgentTokenLifetime,
		SessionLease:         cfg.SessionLease,
		SessionRetention:     cfg.SessionRetention,
		WatchMax:             cfg.WatchMax,
		CatchupMaxAge:        cfg.CatchupMaxAge,
		CatchupMaxMessages:   cfg.CatchupMaxMessages,
		IdempotencyRetention: cfg.IdempotencyRetention,
	}
}

// composeApp is the interim composition, before Foundation 4's stores: the
// three streams' empty handlers over the unwired session and idempotency
// seams, token authentication from the token store, and no start steps.
func composeApp(cfg config.Config, db *store.DB, log *slog.Logger, _ wakePoller) (wire.App, error) {
	impl, err := handlers.Implemented()
	if err != nil {
		return wire.App{}, err
	}
	d := kit.Deps{DB: db, Log: log, Settings: settingsOf(cfg), Sessions: ports.NoSessions{}, Idem: ports.NoIdempotency{DB: db}}
	return wire.App{
		Server:      handlers.New(identity.New(d, identity.Stores{}), chat.New(d, chat.Stores{}), delivery.New(d, delivery.Stores{})),
		Implemented: impl,
		Unsupported: handlers.Unsupported(),
		Auth:        tokens.NewStore(db),
	}, nil
}
