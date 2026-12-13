package wire

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/idempotency"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/sharedsettings"
)

// Stream C's wiring. Only this file changes for it.

// crossSeams sets the seams the streams share on b.Deps. Task B.6 replaces the
// sessions line and Task C.5 the idempotency line.
func crossSeams(b *Base) {
	b.Deps.Sessions = ports.NoSessions{}
	b.Deps.Idem = idempotency.NewStore(b.DB, b.Cfg.IdempotencyRetention)
}

// sharedSettings are the settings the replicas of one deployment share
// (identity-10), as their texts in the config file.
func sharedSettings(c config.Config) map[string]string {
	onOff := func(on bool, yes, no string) string {
		if on {
			return yes
		}
		return no
	}
	return map[string]string{
		"registration":     c.Registration,
		"inboxes":          onOff(c.InboxesEnabled, "enabled", "disabled"),
		"channel_creation": onOff(c.ChannelCreationOpen, "open", "admins"),
	}
}

// sharedSettingsSteps is Task C.2's: record the shared settings, log a
// difference from the recorded values at error level with audit true (ADR 0005
// Decision 19) and keep running, then warn about an open registration on a
// server that is not purely local (ADR 0005 Decision 20). Over no store it
// records nothing.
func sharedSettingsSteps(b *Base) []StartStep {
	return []StartStep{{Name: StepSharedSettings, Run: func(ctx context.Context) error {
		if b.Cfg.Registration == config.RegistrationOpen {
			if nl := b.Cfg.NotLocal(); len(nl) > 0 {
				b.Log.LogAttrs(ctx, slog.LevelWarn, "registration is open on a server that is not purely local",
					slog.String("setting", "registration"), slog.String("not_local", strings.Join(nl, ",")))
			}
		}
		if b.DB == nil {
			return nil
		}
		diffs, err := sharedsettings.Record(ctx, b.DB, sharedSettings(b.Cfg))
		if err != nil {
			return fmt.Errorf("record the shared settings: %w", err)
		}
		for _, m := range diffs {
			b.Log.LogAttrs(ctx, slog.LevelError, "a shared setting differs from the value another replica recorded",
				slog.Bool("audit", true), slog.String("setting", m.Name),
				slog.String("recorded", m.Recorded), slog.String("mine", m.Mine))
		}
		return nil
	}}}
}
