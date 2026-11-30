package health

import (
	"context"
	"errors"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/core/access"
	"github.com/ericfitz/agentmesh/internal/core/channels"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/version"
)

// Service is the health aggregate over a Core.
type Service struct{ *core.Core }

// unavailable maps a store failure to the retryable unavailable error with a
// fixed message; only
// the core's own checks (not_registered, forbidden) pass through unchanged,
// so any other *bus.Error from the store path is still a store failure.
func (s Service) unavailable(err error) error {
	var be *bus.Error
	if errors.As(err, &be) && (be.Code == bus.CodeNotRegistered || be.Code == bus.CodeForbidden) {
		return be
	}
	// A canceled or timed-out request is the caller giving up, not a store
	// failure: answer unavailable but do not log it as one.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		s.Log.Debug("health: request ended", "err", err)
		return &bus.Error{Code: bus.CodeUnavailable, Retryable: true, Message: "store unreachable"}
	}
	// The probe tier is unauthenticated, so the driver text (a Postgres
	// error names host, user and database; SQLite the file path) goes to the
	// log and never to the caller.
	s.Log.Error("health: store unreachable", "err", err)
	return &bus.Error{Code: bus.CodeUnavailable, Retryable: true, Message: "store unreachable"}
}

// Health builds the document for identity; "" is the probe tier. serverVersion
// is the server's version string, passed in so the caller owns where it comes
// from. A store that does not answer is an unavailable error, never a
// document (spec section 3.1, agent decision 3).
func (s Service) Health(ctx context.Context, identity, serverVersion string) (bus.Health, error) {
	schema, err := s.Store.SchemaVersion(ctx)
	if err != nil {
		return bus.Health{}, s.unavailable(err)
	}
	tier := bus.TierProbe
	var (
		notices []bus.Notice
		emb     bus.HealthEmbeddings
	)
	err = s.Store.Read(ctx, func(ctx context.Context, tx store.Tx) error {
		notices, emb = nil, bus.HealthEmbeddings{}
		tier = bus.TierProbe
		p := access.Anonymous
		if identity != "" {
			var err error
			if p, err = access.Resolve(ctx, tx, identity); err != nil {
				return err
			}
		}
		if p != access.Anonymous {
			tier = bus.TierIdentity
			d, err := s.Access.Check(ctx, tx, p, access.Server{}, access.Administer)
			if err != nil {
				return err
			}
			if d.Allowed {
				tier = bus.TierAdmin
			}
		}
		ns, err := s.Notices(ctx, tx)
		if err != nil {
			return err
		}
		notices = append(notices, ns...)
		if identity != "" {
			rep, err := channels.EmbeddingReport(ctx, tx, s.Core)
			if err != nil {
				return err
			}
			emb = rep
		}
		return nil
	})
	if err != nil {
		return bus.Health{}, s.unavailable(err)
	}

	tick, ticked := s.LastMaintenanceTick()
	degraded := len(notices) > 0 || (ticked && tick.LockErr != "")
	for _, j := range tick.Jobs {
		if j.Err != "" {
			degraded = true
		}
	}
	// The signing section exists in server mode only (a trust source); the
	// certificate rules degrade the status at every tier, the object itself
	// is shown at the admin tier only (section 4.14).
	var signing *bus.HealthSigning
	if ts := s.Trust(); ts != nil {
		sg := ts.Signing()
		signing = &sg
		if signingDegraded(sg, s.NowMs()) {
			degraded = true
		}
	}
	h := bus.Health{Status: bus.HealthOK, Tier: tier, Version: serverVersion, ProtocolVersion: version.Protocol, Now: s.NowMs()}
	if degraded {
		h.Status = bus.HealthDegraded
	}
	if tier == bus.TierProbe {
		return h, nil
	}

	h.StartedAt = s.StartedAt().UnixMilli()
	h.Store = &bus.HealthStore{Engine: string(s.Store.Engine()), SchemaVersion: schema}
	if tier != bus.TierAdmin {
		emb.Model, emb.LastError, emb.LastErrorAt, emb.RejectedLast = "", "", 0, ""
		h.Embeddings = &emb
		return h, nil
	}
	h.Embeddings = &emb

	usage, err := channels.Service{Core: s.Core}.Usage(ctx, identity)
	if err != nil {
		return bus.Health{}, s.unavailable(err)
	}
	h.Storage = &usage
	h.Notices = append([]bus.Notice{}, notices...)

	m := &bus.HealthMaintenance{
		IntervalSeconds: s.Cfg.MaintenanceIntervalSeconds,
		Owner:           s.Owner,
		Lock:            bus.LockUnknown,
		Jobs:            []bus.HealthJob{},
	}
	if ticked {
		m.LastTickAt, m.LockError = tick.At, bus.TruncateErrorMessage(tick.LockErr)
		switch {
		case tick.LockErr != "":
			m.Lock = bus.LockUnknown
		case tick.Held:
			m.Lock = bus.LockHeld
		default:
			m.Lock = bus.LockHeldElsewhere
		}
		for _, j := range tick.Jobs {
			m.Jobs = append(m.Jobs, bus.HealthJob{Name: j.Name, Changed: j.Changed, Error: bus.TruncateErrorMessage(j.Err), Skipped: j.Skipped})
		}
	}
	h.Maintenance = m
	h.Signing = signing
	return h, nil
}

// minIntermediateDays is the days left under which the intermediate makes the
// status degraded (section 4.14).
const minIntermediateDays = 30

// signingDegraded applies the rules of section 4.14 to the signing section at
// nowMs: the intermediate expires within 30 days, the last renewal failed, there
// is no leaf or it has expired, or signing has stopped (the intermediate expired
// or its key revoked, or the root expired or not yet valid).
func signingDegraded(sg bus.HealthSigning, nowMs int64) bool {
	return (sg.Intermediate != nil && sg.Intermediate.DaysLeft < minIntermediateDays) ||
		sg.LastFailureAt != 0 ||
		sg.Leaf == nil || sg.Leaf.NotAfter <= nowMs ||
		sg.Stopped != ""
}
