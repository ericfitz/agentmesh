//go:build apitest

package delivery

// RegistryForTest exposes the same registry that accepts live requests.
func RegistryForTest(h Handlers) *Registry { return h.s.Watches }

// IdleForTest checks reservations, held watches and the shared subscription.
func (r *Registry) IdleForTest() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total == 0 && len(r.byIdentity) == 0 && len(r.held) == 0 && r.loop == nil
}
