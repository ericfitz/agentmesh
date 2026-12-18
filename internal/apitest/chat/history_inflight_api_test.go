//go:build apitest

package chat

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

func historyReq(t *testing.T, in *apitest.Instance, a fixture.Agent, path string) (int, http.Header, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+a.Token)
	resp, err := in.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, raw
}

func pauseReq(t *testing.T, in *apitest.Instance, a fixture.Agent, method, path, point string, want int) func() {
	t.Helper()
	reached, release := hook.Pause(t, point)
	done := make(chan int, 1)
	go func() {
		status, _, err := in.TryDo(t.Context(), method, path, &a, nil)
		if err != nil {
			status = 0
		}
		done <- status
	}()
	select {
	case <-reached:
	case code := <-done:
		t.Fatalf("%s %s at %s returned HTTP %d before pause", method, path, point, code)
	case <-time.After(30 * time.Second):
		t.Fatalf("timeout waiting for %s %s at %s", method, path, point)
	}
	return func() {
		release()
		if code := <-done; code != want {
			t.Errorf("paused %s %s at %s returned HTTP %d, want %d", method, path, point, code, want)
		}
	}
}

// TestHistoryInFlightLimit verifies GitHub #166 (ADR 0005 Decision 59):
// getHistory shares the per-identity in-flight limit (2 per replica, 1 when
// pool < 4) before any channel lookup, refusing excess calls identically across
// readable, unreadable, and nonexistent channels while other identities and an
// administrator's credential reset proceed.
func TestHistoryInFlightLimit(t *testing.T) {
	in := apitest.StartReal(t, func(c *config.Config) { c.DBMaxOpenConns = 4; c.DBMaxIdleConns = 4 })
	x := fixture.NewAgent(t, in.Env)
	y := fixture.NewAgent(t, in.Env)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	chRead := fixture.NewChannel(t, in.Env, x)
	chHidden := fixture.NewChannel(t, in.Env, y, messageGrant(t, y, "read"))
	chMissing := chHidden + 999999
	send(t, in, x, chRead, map[string]any{"content": "hello"})

	t.Run("third_refused_and_isolated", func(t *testing.T) {
		rel1 := pauseReq(t, in, x, http.MethodGet, messagesURL(chRead), "chat.history.before_read", http.StatusOK)
		rel2 := pauseReq(t, in, x, http.MethodGet, messagesURL(chRead), "chat.history.after_read", http.StatusOK)

		beforeWaits := in.Store.SQL().Stats().WaitCount
		var first map[string]any
		for label, ch := range map[string]int64{
			"readable":    chRead,
			"unreadable":  chHidden,
			"nonexistent": chMissing,
		} {
			st, hdr, raw := historyReq(t, in, x, messagesURL(ch))
			code, retry, _ := in.Problem(t, raw)
			if st != http.StatusTooManyRequests || code != "rate_limited" || !retry ||
				hdr.Get("Retry-After") != "1" || hdr.Get("Cache-Control") != "no-store" {
				t.Fatalf("%s: HTTP %d code=%q retry=%t retry-after=%q cc=%q",
					label, st, code, retry, hdr.Get("Retry-After"), hdr.Get("Cache-Control"))
			}
			got := comparableProblem(t, raw)
			if first == nil {
				first = got
			} else if !reflect.DeepEqual(got, first) {
				t.Fatalf("%s 429 problem differed from first", label)
			}
		}
		if afterWaits := in.Store.SQL().Stats().WaitCount; afterWaits != beforeWaits {
			t.Fatalf("refused history calls waited on DB pool %d times", afterWaits-beforeWaits)
		}

		// Another identity's history read and an admin reset of X both proceed.
		if page := history(t, in, y, chRead, ""); len(page.Items) != 1 {
			t.Fatalf("identity B history got %d items, want 1", len(page.Items))
		}
		if rstStatus, _ := in.Do(t, http.MethodPost, fmt.Sprintf("/v1/identities/%d/reset-credential", x.ID), &admin, nil); rstStatus != http.StatusOK {
			t.Fatalf("admin reset-credential for X while X at history cap = HTTP %d, want 200", rstStatus)
		}
		rel2()
		rel1()
	})

	t.Run("shared_count_and_recovery", func(t *testing.T) {
		z := fixture.NewAgent(t, in.Env)
		relOpen := pauseReq(t, in, z, http.MethodPost, "/v1/sessions", "delivery.open.before_lock", http.StatusCreated)
		relHist := pauseReq(t, in, z, http.MethodGet, messagesURL(chRead), "chat.history.before_read", http.StatusOK)

		st, hdr, raw := historyReq(t, in, z, messagesURL(chRead))
		code, retry, _ := in.Problem(t, raw)
		if st != http.StatusTooManyRequests || code != "rate_limited" || !retry || hdr.Get("Retry-After") != "1" {
			t.Fatalf("shared-count 2nd getHistory with openSession in flight: HTTP %d code=%q retry=%t retry-after=%q",
				st, code, retry, hdr.Get("Retry-After"))
		}
		relHist()
		relOpen()

		if got := history(t, in, z, chRead, ""); len(got.Items) != 1 {
			t.Fatalf("Z after releasing slots got %d items, want 1", len(got.Items))
		}
	})
}
