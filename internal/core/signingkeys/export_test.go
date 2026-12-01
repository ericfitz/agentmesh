package signingkeys

import (
	"context"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/pki"
	"github.com/ericfitz/agentmesh/internal/provenance"
)

// BusLeaf is busLeaf.
func BusLeaf(v pki.Verified, state string) bus.SigningKey { return busLeaf(v, state) }

// SetChainCheckHook sets the function Load calls before each pki.CheckChain
// (nil clears it): the tests count chain verifications through it.
func SetChainCheckHook(f func()) { chainCheckHook = f }

// SetStartCheckHook sets the function Trust.check calls on entry (nil
// clears it): the tests count the start rules' verifications through it.
func SetStartCheckHook(f func()) { startCheckHook = f }

// Issue issues one leaf the way a renewal does (tests only; Step is the production path).
func (m *Manager) Issue(ctx context.Context) error { return m.issue(ctx) }

// Wake is the channel Reload fills when it makes an issue due and Run waits on.
func (m *Manager) Wake() <-chan struct{} { return m.wake }

// SetRunParkedHook sets the function Run calls just before it waits for its
// timer, the wake channel or its context (nil clears it).
func SetRunParkedHook(f func()) { runParkedHook = f }

// SetTrustReadHook sets the function Run calls before each read of the stored
// trust number that a hint causes (nil clears it).
func SetTrustReadHook(f func()) { trustReadHook = f }

// PayloadOf is payloadOf.
func PayloadOf(hm core.HumanMessage) provenance.Payload { return payloadOf(hm) }
