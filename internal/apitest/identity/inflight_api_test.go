//go:build apitest

package identity_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/oauth"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

// The JTI insert and token issue each lock the caller. Both must fit in
// one slot. Refusal before the first lock must leave the assertion usable.
func TestInFlightOAuth(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) { c.DBMaxOpenConns = 2 })
	key := genAPIEdKey(t, "key")
	name := in.Env.Unique("jwt")
	id := seedJWTAgentWithKeys(t, in, name, []credential.JWK{key.jwk})
	y := in.Env.Unique("other")
	_, secret := seedSecretAgent(t, in, y)
	now, err := in.Store.Now(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	form := func(jti string, k apiEdKey) string {
		return assertionForm(name, oauth.AssertionTypeJWTBearer, signClientEdAssertion(t, k.priv, "key", name, in.URL, jti, now))
	}
	post := func(body string, want int, headers ...string) tokenResp {
		t.Helper()
		st, h, raw := rawReq(t, in, http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", body, headers...)
		if st != want {
			t.Fatalf("token HTTP %d, want %d", st, want)
		}
		var tok tokenResp
		if want == 200 {
			if json.Unmarshal(raw, &tok) != nil || tok.AccessToken == "" {
				t.Fatal("missing token")
			}
		}
		if want == 429 {
			var e struct{ Error string }
			if json.Unmarshal(raw, &e) != nil || e.Error != "temporarily_unavailable" || h.Get("Retry-After") != "1" {
				t.Fatal("wrong OAuth refusal")
			}
		}
		return tok
	}
	tok := post(form("initial", key), 200)
	a := fixture.Agent{ID: id, Token: tok.AccessToken}
	reached, release := hook.Pause(t, "delivery.open.before_lock")
	defer release()
	done := make(chan int, 1)
	go func() { st, _, _ := in.TryDo(t.Context(), "POST", "/v1/sessions", &a, nil); done <- st }()
	select {
	case <-reached:
	case code := <-done:
		t.Fatalf("open HTTP %d before pause", code)
	case <-time.After(30 * time.Second):
		t.Fatal("open did not reach pause")
	}
	retry := form("retry", key)
	post(retry, 429)
	post(form("invalid", genAPIEdKey(t, "key")), 401)
	const basic = "grant_type=client_credentials"
	post(basic, 401, "Authorization", basicHeader(name, "invalid"))
	post(basic, 200, "Authorization", basicHeader(y, secret))
	release()
	if st := <-done; st != 201 {
		t.Fatalf("open HTTP %d", st)
	}
	post(retry, 200)
}
