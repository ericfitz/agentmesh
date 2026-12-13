package use

import "time"
import access "github.com/ericfitz/agentmesh/internal/access"

var _ = access.NewPrincipal(1, "x", access.Agent, true, nil, time.Time{})
