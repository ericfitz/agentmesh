//go:build apitest

package chat

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/handlers/chat"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/idempotency"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/tokens"
	"github.com/ericfitz/agentmesh/internal/wire"
)

// Cancel only after a fresh, successful Run. This leaves the real commit
// undisturbed but makes any subsequent query with the request context fail.
type cancelAfterCommit struct {
	ports.Idempotency
	cancel context.CancelFunc
	key    string
	t      *testing.T
}

func (c cancelAfterCommit) Run(ctx context.Context, r ports.IdemRequest, authorize func(context.Context) error, do func(context.Context, *sql.Tx) (ports.IdemResult, error)) (ports.IdemResult, bool, error) {
	if r.Key != c.key {
		c.t.Fatalf("idempotency key = %q, want %q", r.Key, c.key)
	}
	out, replay, err := c.Idempotency.Run(ctx, r, authorize, do)
	if err == nil && !replay && out.Problem == nil {
		c.cancel()
	}
	return out, replay, err
}

func postCommitHandler(t *testing.T, in *apitest.Instance, a fixture.Agent, key string) (context.Context, chat.Handlers) {
	t.Helper()
	db := in.Store
	p, err := tokens.NewStore(db).Lookup(t.Context(), credential.Hash(a.Token))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(access.WithPrincipal(t.Context(), p))
	t.Cleanup(cancel)
	if key != "" {
		ctx = middleware.WithIdem(ctx, key, [32]byte{1})
	}
	deps := kit.Deps{DB: db, Log: slog.New(slog.DiscardHandler), Settings: wire.SettingsOf(config.Config{InboxesEnabled: true, ChannelCreationOpen: true}), Idem: cancelAfterCommit{Idempotency: idempotency.NewStore(db, 24*time.Hour), cancel: cancel, key: key, t: t}}
	return ctx, chat.New(deps, chat.Stores{Channels: channels.NewStore(db), Messages: messages.NewStore(db)})
}

func TestCreateChannel_NoPostCommitRead(t *testing.T) {
	t.Run("keyless", func(t *testing.T) { checkCreateChannelAfterCommit(t, "") })
	t.Run("keyed", func(t *testing.T) { checkCreateChannelAfterCommit(t, "postcommit-key") })
}

func checkCreateChannelAfterCommit(t *testing.T, key string) {
	in := apitest.StartReal(t)
	a := fixture.NewAgent(t, in.Env)
	ctx, h := postCommitHandler(t, in, a, key)
	name := "general/" + in.Env.Unique("fresh")
	res, err := h.CreateChannel(ctx, api.CreateChannelRequestObject{Body: &api.CreateChannelRequest{Name: name, Kind: "chat"}})
	created, ok := res.(api.CreateChannel201JSONResponse)
	if !errors.Is(ctx.Err(), context.Canceled) || err != nil || !ok {
		t.Fatalf("after commit: ctx=%v response=%T err=%v", ctx.Err(), res, err)
	}
	ch, err := created.Body.AsChannel()
	if err != nil || ch.Id <= 0 || ch.Name != name || time.Time(ch.CreatedAt).IsZero() {
		t.Fatalf("channel %+v: %v", ch, err)
	}
	if got := channelGet(t, in, a, ch.Id); got.Name != name || !time.Time(got.CreatedAt).Equal(time.Time(ch.CreatedAt)) {
		t.Fatalf("committed channel %+v", got)
	}
}

func TestSend_NoPostCommitRead(t *testing.T) {
	t.Run("keyless", func(t *testing.T) { checkSendAfterCommit(t, "") })
	t.Run("keyed", func(t *testing.T) { checkSendAfterCommit(t, "postcommit-key") })
}

func checkSendAfterCommit(t *testing.T, key string) {
	in, a, ch := messageSetup(t)
	ctx, h := postCommitHandler(t, in, a, key)
	res, err := h.SendMessage(ctx, api.SendMessageRequestObject{ChannelId: ch, Body: &api.SendRequest{Content: "committed"}})
	sent, ok := res.(api.SendMessage201JSONResponse)
	if !errors.Is(ctx.Err(), context.Canceled) || err != nil || !ok {
		t.Fatalf("after commit: ctx=%v response=%T err=%v", ctx.Err(), res, err)
	}
	r := sent.Body
	if r.Seq <= 0 || time.Time(r.CreatedAt).IsZero() || r.ThreadRoot == nil || *r.ThreadRoot != r.Seq {
		t.Fatalf("result %+v", r)
	}
	page := history(t, in, a, ch, "")
	if len(page.Items) != 1 || page.Items[0].Seq != r.Seq || !time.Time(page.Items[0].CreatedAt).Equal(time.Time(r.CreatedAt)) {
		t.Fatalf("committed messages %+v", page.Items)
	}
}
