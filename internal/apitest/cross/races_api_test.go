//go:build apitest

package cross

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

func TestRule_api_20_OAuthBoundReal(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
		c.Registration = config.RegistrationOpen
	})
	var reg api.ClientRegistration
	regName := in.Env.Unique("bnd20")
	if st := in.JSON(t, http.MethodPost, "/oauth/register", nil, map[string]any{"client_name": regName}, &reg); st != http.StatusCreated {
		t.Fatalf("seed registerClient = HTTP %d, want 201", st)
	}

	const over = middleware.OAuthBodyBytes + 1 // 65537 bytes
	formBody := append([]byte("grant_type=client_credentials&pad="), bytes.Repeat([]byte("a"), over-len("grant_type=client_credentials&pad="))...)
	jsonPrefix := []byte(`{"client_name":"` + regName + `","pad":"`)
	jsonSuffix := []byte(`"}`)
	jsonBody := make([]byte, 0, over)
	jsonBody = append(jsonBody, jsonPrefix...)
	jsonBody = append(jsonBody, bytes.Repeat([]byte("b"), over-len(jsonPrefix)-len(jsonSuffix))...)
	jsonBody = append(jsonBody, jsonSuffix...)
	if len(formBody) != over || len(jsonBody) != over {
		t.Fatalf("bad body lengths: form=%d json=%d want=%d", len(formBody), len(jsonBody), over)
	}

	endpoints := []struct {
		name        string
		method      string
		path        string
		contentType string
		auth        string
		body        []byte
	}{
		{"issueToken", http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", "", formBody},
		{"revokeToken", http.MethodPost, "/oauth/revoke", "application/x-www-form-urlencoded", "", formBody},
		{"registerClient", http.MethodPost, "/oauth/register", "application/json", "", jsonBody},
		{"updateClient", http.MethodPut, "/oauth/register/" + regName, "application/json", "Bearer " + reg.RegistrationAccessToken, jsonBody},
	}

	for _, ep := range endpoints {
		for _, chunked := range []bool{false, true} {
			mode := "declared"
			if chunked {
				mode = "chunked"
			}
			t.Run(ep.name+"/"+mode, func(t *testing.T) {
				var rd io.Reader = bytes.NewReader(ep.body)
				if chunked {
					// Mask *bytes.Reader so net/http sends chunked transfer encoding (ContentLength == -1).
					rd = struct{ io.Reader }{bytes.NewReader(ep.body)}
				}
				req, err := http.NewRequestWithContext(t.Context(), ep.method, in.URL+ep.path, rd)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", ep.contentType)
				if ep.auth != "" {
					req.Header.Set("Authorization", ep.auth)
				}
				resp, err := in.Client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				raw, rerr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if rerr != nil {
					t.Fatal(rerr)
				}
				if resp.StatusCode != http.StatusRequestEntityTooLarge {
					t.Fatalf("%s/%s: HTTP %d, want 413", ep.name, mode, resp.StatusCode)
				}
				if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
					t.Errorf("%s/%s: Content-Type = %q, want application/problem+json", ep.name, mode, ct)
				}
				code, retryable, _ := in.Problem(t, raw)
				if code != string(problem.PayloadTooLarge) || retryable {
					t.Fatalf("%s/%s: code=%q retryable=%v, want payload_too_large retryable=false", ep.name, mode, code, retryable)
				}
			})
		}
	}
}

func TestRule_api_72_NameRaces(t *testing.T) {
	a, b := apitest.StartRealPair(t, func(c *config.Config) {
		c.RateAuthPerMinute = 100
		c.Registration = config.RegistrationOpen
	})
	adm := fixture.NewAgent(t, a.Env, fixture.WithAdmin())
	ag := fixture.NewAgent(t, a.Env)
	p := a.Env.DB.Dialect().Placeholder

	type reqResult struct {
		status int
		raw    []byte
		err    error
	}

	runPairRace := func(t *testing.T, hookPoint, method, path string, actor *fixture.Agent, body any) (resA, resB reqResult) {
		t.Helper()
		reached, release := hook.Pause(t, hookPoint)
		defer release()

		doneA := make(chan reqResult, 1)
		go func() {
			st, raw, err := a.TryDo(t.Context(), method, path, actor, body)
			doneA <- reqResult{status: st, raw: raw, err: err}
		}()

		select {
		case <-reached:
		case res := <-doneA:
			t.Fatalf("replica A returned before %s: HTTP %d err=%v", hookPoint, res.status, res.err)
		case <-time.After(15 * time.Second):
			t.Fatalf("replica A did not reach %s", hookPoint)
		}

		// Replica B runs while replica A is paused before its lock.
		stB, rawB, errB := b.TryDo(t.Context(), method, path, actor, body)
		resB = reqResult{status: stB, raw: rawB, err: errB}

		release()
		select {
		case resA = <-doneA:
		case <-time.After(15 * time.Second):
			t.Fatalf("replica A did not finish after releasing %s", hookPoint)
		}
		if resA.err != nil || resB.err != nil {
			t.Fatalf("transport error: A=%v B=%v", resA.err, resB.err)
		}
		return resA, resB
	}

	t.Run("createChannel", func(t *testing.T) {
		chName := a.Env.Unique("race72ch")
		resA, resB := runPairRace(t, "chat.create_channel.before_lock", http.MethodPost, "/v1/channels", &ag,
			map[string]any{"name": chName, "kind": "chat"})
		if resB.status != http.StatusCreated {
			t.Fatalf("replica B createChannel = HTTP %d, want 201", resB.status)
		}
		codeA, retryA, _ := a.Problem(t, resA.raw)
		if resA.status != http.StatusConflict || codeA != string(problem.Conflict) || retryA {
			t.Fatalf("replica A createChannel = HTTP %d code=%q retryable=%v, want 409 conflict retryable=false", resA.status, codeA, retryA)
		}
		var n int
		if err := a.Env.DB.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM channels WHERE live_name = "+p(1), chName).Scan(&n); err != nil || n != 1 {
			t.Fatalf("channels row count for %s = (%d, %v), want 1", chName, n, err)
		}
	})

	t.Run("createIdentity", func(t *testing.T) {
		idName := a.Env.Unique("race72id")
		resA, resB := runPairRace(t, "identity.create.before_lock", http.MethodPost, "/v1/identities", &adm,
			map[string]any{"name": idName, "kind": "agent"})
		if resB.status != http.StatusCreated {
			t.Fatalf("replica B createIdentity = HTTP %d, want 201", resB.status)
		}
		codeA, retryA, _ := a.Problem(t, resA.raw)
		if resA.status != http.StatusConflict || codeA != string(problem.Conflict) || retryA {
			t.Fatalf("replica A createIdentity = HTTP %d code=%q retryable=%v, want 409 conflict retryable=false", resA.status, codeA, retryA)
		}
		var n int
		if err := a.Env.DB.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM identities WHERE name = "+p(1), idName).Scan(&n); err != nil || n != 1 {
			t.Fatalf("identities row count for %s = (%d, %v), want 1", idName, n, err)
		}
	})

	t.Run("registerClient", func(t *testing.T) {
		regName := a.Env.Unique("race72reg")
		resA, resB := runPairRace(t, "identity.register.before_lock", http.MethodPost, "/oauth/register", nil,
			map[string]any{"client_name": regName})
		if resB.status != http.StatusCreated {
			t.Fatalf("replica B registerClient = HTTP %d, want 201", resB.status)
		}
		var oerr struct {
			Error string `json:"error"`
		}
		if resA.status != http.StatusConflict || json.Unmarshal(resA.raw, &oerr) != nil || oerr.Error != "invalid_client_metadata" {
			t.Fatalf("replica A registerClient = HTTP %d oauth error=%q, want 409 invalid_client_metadata", resA.status, oerr.Error)
		}
		var n int
		if err := a.Env.DB.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM identities WHERE name = "+p(1), regName).Scan(&n); err != nil || n != 1 {
			t.Fatalf("identities row count for %s = (%d, %v), want 1", regName, n, err)
		}
	})
}
