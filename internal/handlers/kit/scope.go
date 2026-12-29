package kit

import (
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/store/identities"
)

// Scope is a scope as the API shows it.
func Scope(s identities.Scope) api.Scope {
	return api.Scope{
		Id: s.ID, Name: s.Name, State: api.ScopeState(s.State), CreatedAt: api.Time(s.CreatedAt),
		DoneAt: (*api.Time)(s.DoneAt), RetiredAt: (*api.Time)(s.RetiredAt),
	}
}
