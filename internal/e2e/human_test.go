//go:build !windows

package e2e_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// humanReceipt is an MCP receive result with the provenance members (ADR 0019
// spec 2 section 4.14); raw is the text the tool returned.
type humanReceipt struct {
	Messages []struct {
		Seq        int64  `json:"seq"`
		Subject    string `json:"subject"`
		SenderKind string `json:"sender_kind"`
		Origin     struct {
			Email string `json:"email"`
		} `json:"origin"`
		InContext *bool `json:"in_context"`
	} `json:"messages"`
	Dropped []struct {
		Channel string `json:"channel"`
		Seq     int64  `json:"seq"`
		Reason  string `json:"reason"`
	} `json:"dropped"`
	Batch      string `json:"batch"`
	AckIgnored bool   `json:"ack_ignored"`
	raw        string
}

func (r *humanReceipt) UnmarshalJSON(b []byte) error {
	type plain humanReceipt
	r.raw = string(b)
	return json.Unmarshal(b, (*plain)(r))
}

// humanSend sends content to channel as the fixture's human administrator and
// returns the seq.
func humanSend(t *testing.T, h *humanFx, channel, content string) int64 {
	t.Helper()
	body, err := json.Marshal(map[string]string{"content": content})
	if err != nil {
		t.Fatal(err)
	}
	status, res := authedCall(t, h.url(), h.humanBearer(t, h.humanAdmin), http.MethodPost, "/v1/channels/"+channel+"/messages", string(body))
	m, _ := res.(map[string]any)
	seq, _ := m["seq"].(float64)
	if status != http.StatusCreated || seq == 0 {
		t.Fatalf("human send to %s: %d %v", channel, status, res)
	}
	return int64(seq)
}

// tamperSigned changes the signature of the signed column of message seq in
// the server's SQLite file through a handle of the test's own.
func tamperSigned(t *testing.T, sqlitePath string, seq int64) {
	t.Helper()
	db, err := sql.Open("sqlite", sqlitePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var signed string
	if err := db.QueryRow(`SELECT signed FROM messages WHERE seq = ?`, seq).Scan(&signed); err != nil {
		t.Fatal(err)
	}
	i := strings.LastIndex(signed, ".")
	if i < 0 || len(signed)-i < 20 {
		t.Fatalf("signed column %q is not a compact JWS", signed)
	}
	pos := i + 10 // inside the signature, clear of the padding bits at its end
	repl := "A"
	if signed[pos] == 'A' {
		repl = "B"
	}
	tampered := signed[:pos] + repl + signed[pos+1:]
	if _, err := db.Exec(`UPDATE messages SET signed = ? WHERE seq = ?`, tampered, seq); err != nil {
		t.Fatal(err)
	}
}

// authedCall is a by-hand request with a bearer against base.
func authedCall(t *testing.T, base, bearer, method, path, body string) (int, any) {
	t.Helper()
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	return exchange(t, req)
}

// TestHumanSignIn proves both fixtures' human administrator: its provider
// token is exchanged for a bearer that lists the signing keys and sends, and
// an email on neither list is refused.
func TestHumanSignIn(t *testing.T) {
	// The send runs on the in-process server only: a human message signed by
	// the binary server's leaf would make the signing-key-rotation workflow's
	// `revoked/0/human_messages == 0` fail (api/arazzo.yaml). The guard is the
	// send field below, not a check: the workflow's own criterion fails the
	// package if a send is ever added for the binary server, and a second
	// check here would only repeat it.
	servers := []struct {
		name string
		h    *humanFx
		send bool
	}{{"binary", fx.humanFx, false}, {"in-process", slackFx.humanFx, true}}
	for _, s := range servers {
		t.Run(s.name, func(t *testing.T) {
			bearer := s.h.humanBearer(t, s.h.humanAdmin)
			base := s.h.url()
			if status, body := authedCall(t, base, bearer, http.MethodGet, "/v1/admin/signing-keys", ""); status != http.StatusOK {
				t.Fatalf("list signing keys: %d %v, want 200", status, body)
			}
			if s.send {
				const room = "human-room"
				if status, body := authedCall(t, base, bearer, http.MethodPost, "/v1/channels", `{"name":"`+room+`"}`); status != http.StatusCreated {
					t.Fatalf("create channel: %d %v, want 201", status, body)
				}
				if status, body := authedCall(t, base, bearer, http.MethodPost, "/v1/channels/"+room+"/messages", `{"content":"hello from the human administrator"}`); status != http.StatusCreated {
					t.Fatalf("send: %d %v, want 201", status, body)
				}
			}
			if _, err := s.h.exchange(t, "outsider@e2e.test"); err == nil {
				t.Fatal("the exchange for an email on neither list succeeded, want a refusal")
			}
		})
	}
}
