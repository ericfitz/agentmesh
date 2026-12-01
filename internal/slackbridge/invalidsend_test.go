package slackbridge

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/core"
	"github.com/ericfitz/agentmesh/internal/core/identities"
	"github.com/ericfitz/agentmesh/internal/slackapi"
	"github.com/ericfitz/agentmesh/internal/slackapi/slackfake"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/sqlite"
	"github.com/ericfitz/agentmesh/internal/testkit"
)

// invalidSigner is a core.Signer that refuses every message the way
// signingkeys.Manager.Sign answers a malformed Slack timestamp: validation,
// not retryable.
type invalidSigner struct{}

func (invalidSigner) Sign(context.Context, core.HumanMessage) (string, int64, error) {
	return "", 0, core.E(bus.CodeValidation, "the Slack timestamp is malformed")
}
func (invalidSigner) Behind() {}

// fixedTrust is the TrustSource core.New requires beside a Signer.
type fixedTrust struct{}

func (fixedTrust) Bundle() bus.TrustBundle    { return bus.TrustBundle{TrustNumber: 1} }
func (fixedTrust) Signing() bus.HealthSigning { return bus.HealthSigning{} }

// TestInvalidSendIsRecordedAndIgnored: a send the signer answers with
// validation (a malformed slack_ts, mapped by Manager.Sign) is final. The ts
// goes into the drop set and the outcome is OutcomeIgnored; a second pass
// ignores it at the dropped check and writes no message (inbound.go,
// classInvalid branch).
func TestInvalidSendIsRecordedAndIgnored(t *testing.T) {
	ctx := context.Background()
	st, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "ab.db"), sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	c, err := core.New(st, core.Defaults(), core.Options{Now: time.Now, Trust: fixedTrust{}, Signer: invalidSigner{}})
	if err != nil {
		t.Fatal(err)
	}
	const email = "alice@corp.example"
	human, _, err := (identities.Service{Core: c}).CreateIdentityByEmail(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	var b store.Bridge
	if err := st.Tx(ctx, func(ctx context.Context, tx store.Tx) error {
		now := time.Now().UnixMilli()
		if err := tx.CreateScope(ctx, "job1", now); err != nil {
			return err
		}
		seq, err := tx.MaxSeq(ctx)
		if err != nil {
			return err
		}
		ch, err := tx.CreateChannel(ctx, store.ChannelCreate{
			Name: "job1-chat", Kind: store.KindOrdinary, Scope: "job1",
			ACL:        []store.ACLEntry{{Identity: human, Permissions: []store.Permission{store.PermRead, store.PermWrite}}},
			CreatedSeq: seq, CreatedAt: now,
		})
		if err != nil {
			return err
		}
		if b, err = tx.CreateBridge(ctx, store.Bridge{ChannelID: ch.ID, ChannelName: ch.Name, Scope: "job1", SlackName: "job1-chat", CreatedAt: now}); err != nil {
			return err
		}
		if err := tx.SetBridgeSlackChannel(ctx, b.ID, "C1"); err != nil {
			return err
		}
		return tx.SetBridgeLive(ctx, b.ID)
	}); err != nil {
		t.Fatal(err)
	}
	fake := slackfake.New(slackapi.Self{TeamID: "T1", UserID: "UBOT", BotID: "BBOT"})
	fake.AddUser(slackapi.User{ID: "U1", TeamID: "T1", Email: email, DisplayName: "alice"})
	logs := &testkit.LockedBuffer{}
	s, err := New(ctx, c, fake, Config{ArchiveAfterDone: time.Hour, MaxMessageChars: 3000, LockRenew: 10 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	m := slackapi.Message{User: "U1", TS: "1700000000.000100", Text: "hello"}
	for pass := 1; pass <= 2; pass++ {
		got, err := s.handleMessage(ctx, "C1", m, false)
		if got != OutcomeIgnored || err != nil {
			t.Fatalf("pass %d: outcome %q, err %v; want %q, nil", pass, got, err, OutcomeIgnored)
		}
	}
	// The classInvalid branch, not s.drop, recorded it: only that branch logs this line.
	if !strings.Contains(logs.String(), "slack message ignored") {
		t.Fatalf("no classInvalid log line:\n%s", logs.String())
	}
	var dropped bool
	var n int
	if err := st.Read(ctx, func(ctx context.Context, tx store.Tx) error {
		var err error
		if dropped, err = tx.BridgeDropped(ctx, b.ID, m.TS); err != nil {
			return err
		}
		_, err = tx.BridgeMessageByTS(ctx, b.ID, m.TS)
		if err == nil {
			n = 1
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !dropped || n != 0 {
		t.Fatalf("dropped = %v, mapped = %d; want the ts in the drop set and no map row", dropped, n)
	}
}
