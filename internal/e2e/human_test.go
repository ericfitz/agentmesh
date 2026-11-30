//go:build !windows

package e2e_test

import (
	"net/http"
	"strings"
	"testing"
)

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
	// `revoked/0/human_messages == 0` fail (api/arazzo.yaml).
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
