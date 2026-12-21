//go:build apitest

package handlers

import "github.com/ericfitz/agentmesh/internal/handlers/delivery"

// DeliveryForTest returns this instance's delivery handlers for inspecting the watch registry.
func DeliveryForTest(s Server) delivery.Handlers { return s.deliveryHandlers }
