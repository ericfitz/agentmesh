package fixture

import "github.com/ericfitz/agentmesh/internal/handlers/handlerstest"

// Server embeds a type from a package the guard does not walk: the operation
// methods it promotes are declared there, outside the guard's sight.
type Server struct {
	*handlerstest.Stub
}
