package wire_test

import (
	"log/slog"
	"maps"
	"slices"
	"testing"

	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/wire"
)

// Nothing is left unwired: Build's app has the start steps in their order and
// implements exactly the slice's operations and getLiveness. That
// handlers.Unsupported() covers the ledger's thirteen list inputs is
// TestRule_api_13_LedgerMatches.
func TestWire_NothingUnwired(t *testing.T) {
	app, err := wire.Build(config.Config{Listen: "127.0.0.1:8420", InboxesEnabled: true, ChannelCreationOpen: true, BootstrapFile: "bootstrap.yaml"}, nil, slog.New(slog.DiscardHandler), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Stop(t.Context())
	var steps []string
	for _, s := range app.Steps {
		steps = append(steps, s.Name)
	}
	if want := []string{wire.StepSharedSettings, wire.StepBootstrap, wire.StepGeneral, wire.StepInboxBackfill, wire.StepAdminWarning}; !slices.Equal(steps, want) {
		t.Errorf("start steps %v, want %v", steps, want)
	}
	want := []string{
		"createIdentity", "whoami", "listIdentities",
		"createEnrollmentToken", "listEnrollmentTokens", "revokeEnrollmentToken",
		"getAuthorizationServerMetadata", "getInfo", "registerClient", "issueToken",
		"updateClient", "revokeToken", "resetCredential", "retireIdentity",
		"createChannel", "getChannel", "listChannels", "sendMessage", "getHistory",
		"subscribe", "unsubscribe", "openSession", "closeSession", "touchSession",
		"receive", "watch", "getLiveness", "createScope",
		"createTask", "updateTask", "claimTask", "releaseTask",
		"getTask", "listTasks", "listTaskComments", "getTaskHistory",
		"deferTask", "undeferTask", "deleteTask",
		"createMemory", "editMemory", "deleteMemory", "getMemory", "getMemoryHistory",
		"search",
		"memoryFeedback", "restoreMemory", "clearMemoryFlag",
		"getAcl", "changeAcl", "renameChannel", "deleteChannel", "setChannelCatchupBound", "setChannelRetention", "redactMessage",
		"listScopes", "markScopeDone", "retireScope",
	}
	got := slices.Sorted(maps.Keys(app.Implemented))
	if slices.Sort(want); !slices.Equal(got, want) {
		t.Errorf("Implemented = %v, want %v", got, want)
	}
}
