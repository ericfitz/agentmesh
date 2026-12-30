package wire

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/ericfitz/agentmesh/internal/bootstrapfile"
	"github.com/ericfitz/agentmesh/internal/handlers/identity"
	"github.com/ericfitz/agentmesh/internal/httpserver"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/store/bootstrap"
)

// Stream A's wiring. Only this file changes for it.

func identityStores(b *Base) identity.Stores {
	perMin := b.Cfg.RateAuthPerMinute
	if perMin <= 0 {
		perMin = httpserver.DefaultAuthPerMinute
	}
	attempts := oauth.NewAttempts(perMin, time.Now)
	return identity.Stores{
		Identities: b.Identities,
		Channels:   b.Channels,
		Tokens:     b.Tokens,
		Attempts:   attempts,
		Auth:       oauth.NewAuthenticator(b.DB, b.Identities, attempts, b.Deps.Settings.Issuer),
	}
}

func identityHandlers(b *Base, s identity.Stores) identity.Handlers { return identity.New(b.Deps, s) }

// bootstrapSteps loads and applies the configured bootstrap file before the
// listener opens (identity-61 to identity-68, log-05). Over no store or when
// bootstrap_file is unset, it does nothing.
func bootstrapSteps(b *Base) []StartStep {
	if b.Cfg.BootstrapFile == "" {
		return nil
	}
	return []StartStep{{Name: StepBootstrap, Run: func(ctx context.Context) error {
		if b.DB == nil {
			return nil
		}
		f, err := bootstrapfile.Load(b.Cfg.BootstrapFile)
		if err != nil {
			return fmt.Errorf("%q: %w", b.Cfg.BootstrapFile, err)
		}
		res, err := bootstrap.NewStore(b.DB, b.Identities, b.Channels).Apply(ctx, f)
		if err != nil {
			if f.Label != "" {
				return fmt.Errorf("%s: %w", f.Label, err)
			}
			return err
		}
		b.Log.LogAttrs(ctx, slog.LevelInfo, "bootstrap applied",
			slog.Bool("audit", true),
			slog.String("label", f.Label),
			slog.Int("created", len(res.Created)),
			slog.Int("readded", len(res.Readded)),
			slog.Int("skipped", len(res.Skipped)),
			slog.Int("unchanged", res.Unchanged))
		for _, entry := range res.Created {
			b.Log.LogAttrs(ctx, slog.LevelInfo, "bootstrap created entry",
				slog.Bool("audit", true),
				slog.String("label", f.Label),
				slog.String("entry", entry))
		}
		for _, name := range res.Readded {
			b.Log.LogAttrs(ctx, slog.LevelWarn, "bootstrap added administrator reference to existing identity",
				slog.Bool("audit", true),
				slog.String("label", f.Label),
				slog.String("entry", "admins["+name+"]"),
				slog.String("identity", name))
		}
		for _, name := range res.Skipped {
			b.Log.LogAttrs(ctx, slog.LevelWarn, "bootstrap skipped administrator reference for retired identity",
				slog.Bool("audit", true),
				slog.String("label", f.Label),
				slog.String("entry", "admins["+name+"]"),
				slog.String("identity", name))
		}
		return nil
	}}}
}

// adminWarningSteps warns at start whenever no live administrator exists
// (identity-66, ADR 0005 Decision 17). Over no store it does nothing.
func adminWarningSteps(b *Base) []StartStep {
	return []StartStep{{Name: StepAdminWarning, Run: func(ctx context.Context) error {
		if b.DB == nil {
			return nil
		}
		n, err := b.Identities.LiveAdminCount(ctx, b.DB.SQL())
		if err != nil {
			return fmt.Errorf("count live administrators: %w", err)
		}
		if n == 0 {
			b.Log.LogAttrs(ctx, slog.LevelWarn, "no administrator exists")
		}
		return nil
	}}}
}
