package wire

import (
	"log/slog"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
	"github.com/ericfitz/agentmesh/internal/store/wake"
)

// Base is what every stream's wiring starts from: the configuration, the
// store, the logger, the wake poller (nil when a caller runs none), the
// stores of Foundation 4 and the handlers' shared dependencies. Build fills
// the stores first, then kit.Deps, which crossSeams completes.
type Base struct {
	Cfg    config.Config
	DB     *store.DB
	Log    *slog.Logger
	Poller *wake.Poller

	Tokens     *tokens.Store
	Channels   *channels.Store
	Delivery   *storedelivery.Store
	Identities *identities.Store

	Deps kit.Deps
}

// SettingsOf is the handlers' view of cfg. Issuer is left empty: Build sets
// it, because config.Config.Issuer can fail.
func SettingsOf(cfg config.Config) kit.Settings {
	return kit.Settings{
		Access:                 access.NewSettings(cfg.InboxesEnabled, cfg.ChannelCreationOpen),
		Registration:           cfg.Registration,
		AgentTokenLifetime:     cfg.AgentTokenLifetime,
		RegistrationTokenGrace: cfg.RegistrationTokenGrace,
		WatchMax:               cfg.WatchMax,
	}
}

// Build composes the app: the stores of Foundation 4, then each stream's
// stores (identityStores, chatStores, deliveryStores, taskStores, memoryStores, searchStores), the seams between them
// (crossSeams), each stream's handlers (identityHandlers, chatHandlers,
// deliveryHandlers, taskHandlers, memoryHandlers, searchHandlers) and the start steps, in the order they run. A stream edits
// only its own file. A nil db or poller builds the same app over no store, for
// tests that reach no store.
func Build(cfg config.Config, db *store.DB, log *slog.Logger, poller *wake.Poller) (App, error) {
	impl, err := handlers.Implemented()
	if err != nil {
		return App{}, err
	}
	issuer, err := cfg.Issuer()
	if err != nil {
		return App{}, err
	}
	b := &Base{Cfg: cfg, DB: db, Log: log, Poller: poller}
	b.Tokens = tokens.NewStore(db)
	b.Channels = channels.NewStore(db)
	b.Delivery = newDeliveryStore(b)
	b.Identities = identities.NewStore(db, identities.Seams{Inbox: b.Delivery, Reset: b.Delivery, Retire: b.Delivery})
	settings := SettingsOf(cfg)
	settings.Issuer = issuer
	b.Deps = kit.Deps{DB: db, Log: log, Settings: settings}

	is, cs, ds, ts, ms, ss := identityStores(b), chatStores(b), deliveryStores(b), taskStores(b), memoryStores(b), searchStores(b)
	crossSeams(b)
	srv := handlers.New(identityHandlers(b, is), chatHandlers(b, cs), deliveryHandlers(b, ds), taskHandlers(b, ts), memoryHandlers(b, ms), searchHandlers(b, ss))

	var steps []StartStep
	for _, group := range [][]StartStep{sharedSettingsSteps(b), bootstrapSteps(b), generalSteps(b), backfillSteps(b), adminWarningSteps(b)} {
		steps = append(steps, group...)
	}
	return App{Server: srv, Implemented: impl, Unsupported: handlers.Unsupported(), Auth: b.Tokens, Steps: steps, Stop: ds.Watches.Stop, Settings: settings, Maintain: maintain(b, ts, ms)}, nil
}
