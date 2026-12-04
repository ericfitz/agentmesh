package client

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/version"
)

func TestDiscoverServer(t *testing.T) {
	base := startServer(t)
	info, err := DiscoverServer(context.Background(), nil, base)
	if err != nil {
		t.Fatal(err)
	}
	if info.ProtocolVersion != version.Protocol {
		t.Errorf("ProtocolVersion = %q, want %q", info.ProtocolVersion, version.Protocol)
	}
	if info.ServerVersion == "" {
		t.Error("ServerVersion is empty")
	}
}

func TestProbeHealth(t *testing.T) {
	base := startServer(t)
	h, err := ProbeHealth(context.Background(), &http.Client{Timeout: 10 * time.Second}, base)
	if err != nil {
		t.Fatal(err)
	}
	if h.Tier != bus.TierProbe {
		t.Errorf("Tier = %q, want probe", h.Tier)
	}
}
