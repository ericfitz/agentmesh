package delivery

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/problem"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/messages"
)

func TestReceiveParams(t *testing.T) {
	empty := []int64{}
	for _, body := range []*api.ReceiveJSONRequestBody{nil, {}, {Channels: &empty}} {
		p := receiveParams(body)
		if p.Count != 0 || p.IncludeOwn || p.Filter != nil || p.Ack != "" {
			t.Fatal("absent fields must retain the store defaults")
		}
	}
	ack, count, own := "b_9.2", 7, true
	ids := []int64{3, 5}
	p := receiveParams(&api.ReceiveJSONRequestBody{Ack: &ack, Count: &count, IncludeOwn: &own, Channels: &ids})
	if p.Count != count || !p.IncludeOwn || !slices.Equal(p.Filter, ids) || p.Ack != ack {
		t.Fatal("request fields lost")
	}
}

func TestBatchBody_Empty(t *testing.T) {
	for _, token := range []string{"", "b_2.4"} {
		b, err := batchBody(storedelivery.Batch{Token: token})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(b)
		if err != nil || !bytes.Contains(raw, []byte(`"messages":[]`)) || bytes.Contains(raw, []byte(`"gaps"`)) {
			t.Fatal("empty batch needs an empty messages array and no gaps")
		}
		if token == "" && b.BatchToken != nil || token != "" && (b.BatchToken == nil || *b.BatchToken != token) {
			t.Fatal("pending and idle batches must be distinguishable")
		}
	}
}

func TestBatchBody_RedactionAndSession(t *testing.T) {
	session, reply := int64(47), int64(10)
	at := time.Date(2026, 12, 1, 4, 5, 6, 0, time.UTC)
	first := messages.Message{Seq: 12, ChannelID: 3, SenderID: 5, SenderKind: access.Agent, SessionID: &session, DisplayName: "sender/a", CreatedAt: at, Type: "chat", ReplyTo: &reply, ThreadRoot: 8, Subject: "subject", Content: "body", Metadata: map[string]string{"branch": "main"}}
	second := first
	second.Redacted = true
	second.Seq = 13
	second.Content, second.Subject, second.Metadata = "omit body", "omit subject", map[string]string{"omit": "metadata"}
	third := messages.Message{Seq: 14, ChannelID: 7, SenderID: 6, SenderKind: access.Human, CreatedAt: at, Type: "chat", ThreadRoot: 14, Content: "other", DisplayName: "omit display"}
	out, err := batchBody(storedelivery.Batch{Token: "b_2.5", Messages: []messages.Message{first, second, third}, Gaps: []storedelivery.Gap{
		{ChannelID: 3, FromSeq: 1, ToSeq: 2, Reason: "catch_up"},
		{ChannelID: 7, FromSeq: 3, ToSeq: 4, Reason: "catch_up"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(out)
	if err != nil || bytes.Contains(raw, []byte("omit")) {
		t.Fatal("unavailable fields reached the response")
	}
	if len(out.Messages) != 3 || out.Gaps == nil || len(*out.Gaps) != 2 {
		t.Fatal("message or gap count changed")
	}
	for i, id := range []int64{3, 7} {
		g := (*out.Gaps)[i]
		if g.Channel == nil || *g.Channel != id || g.FromSeq != int64(i*2+1) || g.ToSeq != int64(i*2+2) || g.Reason != "catch_up" {
			t.Fatal("changed gap")
		}
	}
	m := out.Messages[0]
	if m.Seq != 12 || m.Channel != 3 || m.Sender != 5 || m.SenderKind != "agent" || m.Session == nil || *m.Session != "47" || m.DisplayName == nil || *m.DisplayName != "sender/a" || !time.Time(m.CreatedAt).Equal(at) || m.Type != "chat" || m.ReplyTo == nil || *m.ReplyTo != reply || m.ThreadRoot != 8 || m.Redacted || m.Content == nil || *m.Content != "body" || m.Subject == nil || *m.Subject != "subject" || m.Metadata == nil || (*m.Metadata)["branch"] != "main" {
		t.Fatal("wrong delivered message")
	}
	m = out.Messages[1]
	if m.Seq != 13 || !m.Redacted || m.Content != nil || m.Subject != nil || m.Metadata != nil || m.Sender != 5 || m.ThreadRoot != 8 {
		t.Fatal("wrong redacted message")
	}
	m = out.Messages[2]
	if m.Seq != 14 || m.SenderKind != "human" || m.Session != nil || m.DisplayName != nil || m.Subject != nil || m.Metadata != nil || m.ReplyTo != nil {
		t.Fatal("sessionless message gained optional fields")
	}
}

// Do not reach the store before authentication.
func TestReceive_RequiresPrincipal(t *testing.T) {
	result, err := (Handlers{}).Receive(t.Context(), api.ReceiveRequestObject{})
	if p, ok := errors.AsType[*problem.Error](err); !ok || p.Code != problem.Unauthenticated || result != nil {
		t.Fatalf("missing authentication: %v", err)
	}
}
