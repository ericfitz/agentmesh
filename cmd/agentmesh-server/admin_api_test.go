//go:build apitest

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/identities"
	"github.com/ericfitz/agentmesh/internal/store/idrow"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func runAdminSplit(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	code = run(t.Context(), args, nil, &outBuf, &errBuf)
	return code, outBuf.String(), errBuf.String()
}

// adminRun runs "admin <cmd> --config cfg more...", where cmd is a group and a verb.
func adminRun(t *testing.T, cfg, cmd string, more ...string) (code int, stdout, stderr string) {
	t.Helper()
	args := append([]string{"admin"}, strings.Fields(cmd)...)
	return runAdminSplit(t, append(append(args, "--config", cfg), more...)...)
}

// adminOK runs a command that must exit 0 and, unless out is nil, decodes its
// stdout into out.
func adminOK(t *testing.T, out any, cfg, cmd string, more ...string) (stdout, stderr string) {
	t.Helper()
	code, stdout, stderr := adminRun(t, cfg, cmd, more...)
	if code != exitOK {
		t.Fatalf("%s %v: exit %d: %s", cmd, more, code, stderr)
	}
	if out != nil {
		if err := json.Unmarshal([]byte(stdout), out); err != nil {
			t.Fatalf("%s %v: parse %q: %v", cmd, more, stdout, err)
		}
	}
	return stdout, stderr
}

// adminRefused runs a command that must exit 1 with empty stdout and every
// want on stderr.
func adminRefused(t *testing.T, cfg, cmd string, more []string, wants ...string) (stderr string) {
	t.Helper()
	code, stdout, stderr := adminRun(t, cfg, cmd, more...)
	missing := slices.ContainsFunc(wants, func(w string) bool { return !strings.Contains(stderr, w) })
	if code != exitFailure || stdout != "" || missing {
		t.Fatalf("%s %v: code=%d stdout=%q stderr=%q, want refusal with %v", cmd, more, code, stdout, stderr, wants)
	}
	return stderr
}

// adminSilent runs an admins command that must exit 0 with empty stdout.
func adminSilent(t *testing.T, cfg, cmd, name string) {
	t.Helper()
	if stdout, _ := adminOK(t, nil, cfg, cmd, "--name", name); stdout != "" {
		t.Fatalf("%s %s: stdout=%q", cmd, name, stdout)
	}
}

func startServingReplica(t *testing.T, cfgPath string) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var out syncBuf
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"serve", "--config", cfgPath}, nil, &out, &out) }()
	t.Cleanup(func() {
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("serve exited %d: %s", code, out.String())
			}
		case <-time.After(15 * time.Second):
			t.Error("serve did not stop within 15 seconds")
		}
	})
	deadline := time.Now().Add(60 * time.Second)
	for {
		for _, l := range strings.Split(out.String(), "\n") {
			var m map[string]any
			if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "serving" {
				if addr, ok := m["address"].(string); ok && addr != "" {
					return addr
				}
			}
		}
		select {
		case code := <-done:
			t.Fatalf("serve exited early (%d): %s", code, out.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve did not start: %s", out.String())
		}
	}
}

func issueOAuthToken(t *testing.T, addr, clientID, clientSecret string) string {
	t.Helper()
	form := url.Values{"grant_type": {"client_credentials"}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(clientID, clientSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /oauth/token = %d (%s)", resp.StatusCode, string(body))
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		t.Fatalf("parse /oauth/token response: %v (%s)", err, string(body))
	}
	return tok.AccessToken
}

func apiGET(t *testing.T, addr, path, bearer string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func openSession(t *testing.T, addr, bearer, hint string) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"hint": hint})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/v1/sessions", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/sessions = %d, want 201", resp.StatusCode)
	}
}

func newIdentitiesStore(x *storetest.Env) *identities.Store {
	ch := channels.NewStore(x.DB)
	del := storedelivery.NewStore(x.DB, ch, storedelivery.Options{Inboxes: true})
	return identities.NewStore(x.DB, identities.Seams{Inbox: del})
}

func createScope(t *testing.T, x *storetest.Env, ids *identities.Store, scName string) int64 {
	t.Helper()
	var scID int64
	if err := x.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		var err error
		scID, err = ids.CreateScope(t.Context(), tx, scName)
		return err
	}); err != nil {
		t.Fatalf("CreateScope(%s): %v", scName, err)
	}
	return scID
}

// clearAdminsForHostTest clears admin_refs and admin flags in the package's
// shared test schema for TestRule_identity_43_HostExempt; safe because no test
// in cmd/agentmesh-server uses t.Parallel() or relies on pre-existing admins.
func clearAdminsForHostTest(t *testing.T, x *storetest.Env, ids *identities.Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	defer cancel()
	d := x.DB.Dialect()
	adminIDs := func() []int64 {
		rows, err := x.DB.SQL().QueryContext(ctx, "SELECT identity_id FROM admin_refs")
		if err != nil {
			t.Fatalf("list admin_refs: %v", x.DB.Describe("list admin_refs", err))
		}
		defer func() { _ = rows.Close() }()
		var out []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatalf("scan admin_ref: %v", err)
			}
			out = append(out, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate admin_refs: %v", err)
		}
		return out
	}()
	for _, id := range adminIDs {
		if err := x.DB.InTx(ctx, func(tx *sql.Tx) error {
			return ids.RemoveAdmin(ctx, tx, id, true)
		}); err != nil {
			t.Fatalf("clear admin %d: %v", id, err)
		}
	}
	if _, err := x.DB.SQL().ExecContext(ctx,
		"UPDATE identities SET admin = "+d.Placeholder(1)+" WHERE admin = "+d.Placeholder(2),
		d.Bool(false), d.Bool(true)); err != nil {
		t.Fatalf("clear admin flags: %v", err)
	}
}

func TestRule_identity_60_HostCommands(t *testing.T) {
	x := env(t)
	cfgPath := writeStoreConfig(t, x.Config, nil)
	ids := newIdentitiesStore(x)
	addr := startServingReplica(t, cfgPath)

	// 1. admin identity create (client_secret_basic) -> JSON on stdout, works on live replica.
	agName := x.Unique("hcr")
	var created api.CreatedIdentity
	adminOK(t, &created, cfgPath, "identity create", "--name", agName)
	if created.Identity.Name != agName || created.Identity.Kind != api.IdentityKindAgent || created.Identity.Admin {
		t.Fatalf("unexpected CreatedIdentity: %+v", created.Identity)
	}
	if created.ClientSecret == nil || *created.ClientSecret == "" || created.RegistrationAccessToken == nil || *created.RegistrationAccessToken == "" {
		t.Fatalf("expected client_secret and registration_access_token, got %+v", created)
	}
	bearer := issueOAuthToken(t, addr, agName, *created.ClientSecret)
	if st := apiGET(t, addr, "/v1/whoami", bearer); st != http.StatusOK {
		t.Fatalf("whoami with host-created agent = %d, want 200", st)
	}

	// 2. admin identity create with --scope (by name) and --jwks-file (private_key_jwt).
	scName := x.Unique("hsc")
	scID := createScope(t, x, ids, scName)
	jwksPath := filepath.Join(t.TempDir(), "jwks.json")
	if err := os.WriteFile(jwksPath, []byte(makeEd25519JWKSJSON(t, false)), 0o600); err != nil {
		t.Fatal(err)
	}
	jwtName := x.Unique("hjwt")
	var createdJWT api.CreatedIdentity
	adminOK(t, &createdJWT, cfgPath, "identity create", "--name", jwtName, "--scope", scName, "--jwks-file", jwksPath)
	if createdJWT.Identity.Scope == nil || *createdJWT.Identity.Scope != scID {
		t.Fatalf("scope = %v, want %d", createdJWT.Identity.Scope, scID)
	}
	if createdJWT.ClientSecret != nil {
		t.Fatalf("private_key_jwt must not emit client_secret")
	}
	if createdJWT.RegistrationAccessToken == nil || *createdJWT.RegistrationAccessToken == "" {
		t.Fatalf("expected registration_access_token for private_key_jwt")
	}

	// Unknown scope name exits 1 naming the scope.
	unkScope := x.Unique("unksc")
	adminRefused(t, cfgPath, "identity create", []string{"--name", x.Unique("hunk"), "--scope", unkScope}, "not_found", unkScope)

	// 3. admin identity reset-credential revokes old token and prints single-use enrollment token.
	var resetRes api.ResetCredentialResult
	adminOK(t, &resetRes, cfgPath, "identity reset-credential", "--name", agName)
	if resetRes.EnrollmentToken == nil || *resetRes.EnrollmentToken == "" || resetRes.ExpiresAt == nil {
		t.Fatalf("unexpected ResetCredentialResult: %+v", resetRes)
	}
	if st := apiGET(t, addr, "/v1/whoami", bearer); st != http.StatusUnauthorized {
		t.Fatalf("whoami after host reset-credential = %d, want 401", st)
	}
	// Resetting server identity -> exit 1 conflict.
	adminRefused(t, cfgPath, "identity reset-credential", []string{"--name", "server"}, "conflict")

	// 4. admin enrollment-token create with flags + unknown scope refusal.
	lbl := x.Unique("hlbl")
	bindName := x.Unique("hbind")
	var createdTok api.CreatedEnrollmentToken
	adminOK(t, &createdTok, cfgPath, "enrollment-token create",
		"--uses", "3", "--expires-in", "300", "--label", lbl, "--identity-name", bindName, "--scope", scName)
	if createdTok.Token == "" || createdTok.EnrollmentToken.UsesLeft != 3 ||
		createdTok.EnrollmentToken.Label == nil || *createdTok.EnrollmentToken.Label != lbl ||
		createdTok.EnrollmentToken.IdentityName == nil || *createdTok.EnrollmentToken.IdentityName != bindName ||
		createdTok.EnrollmentToken.Scope == nil || *createdTok.EnrollmentToken.Scope != scID {
		t.Fatalf("unexpected CreatedEnrollmentToken: %+v", createdTok)
	}
	adminRefused(t, cfgPath, "enrollment-token create", []string{"--uses", "1", "--scope", unkScope}, "not_found", unkScope)

	// 5. admin enrollment-token revoke + unknown id refusal.
	tokIDStr := strconv.FormatInt(createdTok.EnrollmentToken.Id, 10)
	var revokedTok api.EnrollmentToken
	adminOK(t, &revokedTok, cfgPath, "enrollment-token revoke", "--id", tokIDStr)
	if revokedTok.Id != createdTok.EnrollmentToken.Id || revokedTok.RevokedAt == nil {
		t.Fatalf("unexpected revoked token: %+v", revokedTok)
	}
	adminRefused(t, cfgPath, "enrollment-token revoke", []string{"--id", "999999999"}, "not_found")

	// 6. admin enrollment-token list over 201 tokens prints all 201+ in one document.
	seededIDs := make(map[int64]bool, 201)
	if err := x.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		for i := range 201 {
			tok, _, err := ids.IssueEnrollToken(t.Context(), tx, identities.NewEnrollToken{
				Label:    fmt.Sprintf("lst-%d", i),
				Uses:     1,
				Lifetime: time.Hour,
			})
			if err != nil {
				return err
			}
			seededIDs[tok.ID] = true
		}
		return nil
	}); err != nil {
		t.Fatalf("seed 201 enrollment tokens: %v", err)
	}
	var page api.EnrollmentTokenPage
	adminOK(t, &page, cfgPath, "enrollment-token list")
	if len(page.Items) < 201 {
		t.Fatalf("listed %d tokens, want >= 201", len(page.Items))
	}
	seen := make(map[int64]bool, len(page.Items))
	var prevID int64
	for _, it := range page.Items {
		if it.Id <= prevID {
			t.Fatalf("items not strictly ascending: %d after %d", it.Id, prevID)
		}
		prevID = it.Id
		seen[it.Id] = true
	}
	for id := range seededIDs {
		if !seen[id] {
			t.Fatalf("seeded token %d missing from enrollment-token list", id)
		}
	}

	// 7. admin admins add / remove (plus scoped, server, and unknown-name refusals).
	for _, step := range []struct {
		cmd   string
		admin bool
	}{{"admins add", true}, {"admins remove", false}} {
		adminSilent(t, cfgPath, step.cmd, agName)
		v, err := idrow.ViewByName(t.Context(), x.DB.SQL(), x.DB.Dialect(), agName)
		if err != nil || v.Admin() != step.admin {
			t.Fatalf("after %s: view=(%v, %v), want admin=%v", step.cmd, v, err, step.admin)
		}
	}
	// Scoped and server identities cannot be admin -> conflict.
	for _, refused := range []string{jwtName, "server"} {
		adminRefused(t, cfgPath, "admins add", []string{"--name", refused}, "conflict")
	}
	// Unknown identity on admins add & admins remove -> exit 1 not_found.
	unkName := x.Unique("unkid")
	for _, cmd := range []string{"admins add", "admins remove"} {
		adminRefused(t, cfgPath, cmd, []string{"--name", unkName}, "not_found")
	}

	// 8. CheckStartup refusal: connecting as schema owner exits 1 with start check and modifies nothing.
	badCfg := writeStoreConfig(t, x.ExtraOwner(t, 1).Login, nil)
	adminRefused(t, badCfg, "enrollment-token list", nil, "start check")
}

func TestRule_identity_43_HostExempt(t *testing.T) {
	x := env(t)
	cfgPath := writeStoreConfig(t, x.Config, nil)
	ids := newIdentitiesStore(x)
	clearAdminsForHostTest(t, x, ids)

	// Seed one live admin; host admins remove must succeed even though it is the last live admin.
	soleName := x.Unique("soleadm")
	soleID := storetest.SeedIdentity(t, x, soleName, access.Agent, false)
	if err := x.DB.InTx(t.Context(), func(tx *sql.Tx) error {
		return ids.AddAdmin(t.Context(), tx, soleID)
	}); err != nil {
		t.Fatalf("AddAdmin: %v", err)
	}
	wantAdmins := func(want int, when string) {
		t.Helper()
		cnt, err := ids.LiveAdminCount(t.Context(), x.DB.SQL())
		if err != nil || cnt != want {
			t.Fatalf("LiveAdminCount %s = (%d, %v), want %d", when, cnt, err, want)
		}
	}
	wantAdmins(1, "after seed")
	adminSilent(t, cfgPath, "admins remove", soleName)
	wantAdmins(0, "after host remove of the last live admin")

	// Zero-admin recovery: host admins add restores an administrator without any API token.
	adminSilent(t, cfgPath, "admins add", soleName)
	wantAdmins(1, "after recovery")

	// Host identity retire of the LAST live administrator must also succeed
	// (identity-43 host exemption), clear admin=false, and leave zero live admins.
	recName := x.Unique("recadm")
	storetest.SeedIdentity(t, x, recName, access.Agent, false)
	var retired api.Identity
	adminOK(t, &retired, cfgPath, "identity retire", "--name", soleName)
	if retired.Name != soleName || retired.Admin || retired.RetiredAt == nil {
		t.Fatalf("unexpected retired sole admin: %+v", retired)
	}
	wantAdmins(0, "after host retire")

	// Zero-admin recovery after retiring last admin: host admins add restores an administrator.
	adminSilent(t, cfgPath, "admins add", recName)
	wantAdmins(1, "after retire recovery")
}

func TestAdmin_WhileServing(t *testing.T) {
	x := env(t)
	cfgPath := writeStoreConfig(t, x.Config, nil)
	addr := startServingReplica(t, cfgPath)

	// Create an agent via host CLI and obtain a live bearer token from the serving replica.
	agName := x.Unique("wserv")
	var created api.CreatedIdentity
	adminOK(t, &created, cfgPath, "identity create", "--name", agName)
	bearer := issueOAuthToken(t, addr, agName, *created.ClientSecret)

	// Not an admin yet -> admin endpoint answers 403 forbidden.
	if st := apiGET(t, addr, "/v1/enrollment-tokens", bearer); st != http.StatusForbidden {
		t.Fatalf("before admins add: GET /v1/enrollment-tokens = %d, want 403", st)
	}

	// Host admins add -> next request on the SAME serving replica succeeds (200 OK).
	adminSilent(t, cfgPath, "admins add", agName)
	if st := apiGET(t, addr, "/v1/enrollment-tokens", bearer); st != http.StatusOK {
		t.Fatalf("after admins add: GET /v1/enrollment-tokens = %d, want 200", st)
	}

	// Host admins remove -> next request on the SAME serving replica is 403 forbidden.
	adminSilent(t, cfgPath, "admins remove", agName)
	if st := apiGET(t, addr, "/v1/enrollment-tokens", bearer); st != http.StatusForbidden {
		t.Fatalf("after admins remove: GET /v1/enrollment-tokens = %d, want 403", st)
	}

	// Host reset-credential -> next request with the existing bearer token is 401 unauthenticated.
	adminOK(t, nil, cfgPath, "identity reset-credential", "--name", agName)
	if st := apiGET(t, addr, "/v1/whoami", bearer); st != http.StatusUnauthorized {
		t.Fatalf("after reset-credential: GET /v1/whoami = %d, want 401", st)
	}

	// Host identity retire -> revokes bearer token and closes open sessions on
	// the live replica immediately on the next request.
	retName := x.Unique("wservret")
	var retCreated api.CreatedIdentity
	adminOK(t, &retCreated, cfgPath, "identity create", "--name", retName)
	retBearer := issueOAuthToken(t, addr, retName, *retCreated.ClientSecret)
	if st := apiGET(t, addr, "/v1/whoami", retBearer); st != http.StatusOK {
		t.Fatalf("before retire: GET /v1/whoami = %d, want 200", st)
	}
	// Open a session on the live replica so host retire must close it via OnRetire.
	openSession(t, addr, retBearer, "host-retire")

	adminOK(t, nil, cfgPath, "identity retire", "--name", retName)
	if st := apiGET(t, addr, "/v1/whoami", retBearer); st != http.StatusUnauthorized {
		t.Fatalf("after retire: GET /v1/whoami = %d, want 401", st)
	}
	var openSessions int
	if err := x.DB.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM sessions WHERE identity_id = "+x.DB.Dialect().Placeholder(1)+" AND closed_at IS NULL",
		retCreated.Identity.Id).Scan(&openSessions); err != nil {
		t.Fatalf("count open sessions after retire: %v", err)
	}
	if openSessions != 0 {
		t.Fatalf("open sessions after host retire = %d, want 0", openSessions)
	}
}

func TestAdmin_IdentityRetire(t *testing.T) {
	x := env(t)
	cfgPath := writeStoreConfig(t, x.Config, nil)
	addr := startServingReplica(t, cfgPath)

	agName := x.Unique("hret")
	var created api.CreatedIdentity
	adminOK(t, &created, cfgPath, "identity create", "--name", agName)
	targetID := created.Identity.Id

	// Obtain a live bearer token, open a session (subscribing to inbox), and issue a bound enrollment token.
	bearer := issueOAuthToken(t, addr, agName, *created.ClientSecret)
	openSession(t, addr, bearer, "retire-full")
	var boundTok api.CreatedEnrollmentToken
	adminOK(t, &boundTok, cfgPath, "enrollment-token create", "--uses", "1", "--identity-name", agName)

	// Verify live state exists before retire.
	p := x.DB.Dialect().Placeholder
	countQuery := func(q string, arg int64) int {
		t.Helper()
		var n int
		if err := x.DB.SQL().QueryRowContext(t.Context(), q, arg).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	// Verify live Stream A and Stream B state exists before retire so post-retire
	// zero assertions cannot pass vacuously.
	if n := countQuery("SELECT count(*) FROM credentials WHERE identity_id = "+p(1)+" AND revoked_at IS NULL", targetID); n < 1 {
		t.Fatalf("pre-retire live credentials = %d, want >= 1", n)
	}
	if n := countQuery("SELECT count(*) FROM reg_tokens WHERE identity_id = "+p(1)+" AND revoked_at IS NULL", targetID); n < 1 {
		t.Fatalf("pre-retire live reg_tokens = %d, want >= 1", n)
	}
	if n := countQuery("SELECT count(*) FROM server_tokens WHERE identity_id = "+p(1), targetID); n < 1 {
		t.Fatalf("pre-retire server_tokens = %d, want >= 1", n)
	}
	if n := countQuery("SELECT count(*) FROM enroll_tokens WHERE id = "+p(1)+" AND revoked_at IS NULL", boundTok.EnrollmentToken.Id); n != 1 {
		t.Fatalf("pre-retire live bound enroll_token %d count = %d, want 1", boundTok.EnrollmentToken.Id, n)
	}
	if n := countQuery("SELECT count(*) FROM sessions WHERE identity_id = "+p(1)+" AND closed_at IS NULL", targetID); n != 1 {
		t.Fatalf("pre-retire open sessions = %d, want 1", n)
	}
	if n := countQuery("SELECT count(*) FROM subscriptions WHERE identity_id = "+p(1), targetID); n < 1 {
		t.Fatalf("pre-retire subscriptions = %d, want >= 1", n)
	}
	if n := countQuery("SELECT count(*) FROM channels WHERE owner_id = "+p(1)+" AND kind = 'inbox' AND live_name IS NOT NULL", targetID); n != 1 {
		t.Fatalf("pre-retire live inbox = %d, want 1", n)
	}

	// A rotated registration token has a grace period; retire must clear it.
	res, err := x.DB.SQL().ExecContext(t.Context(),
		"UPDATE reg_tokens SET grace_until = "+x.DB.Dialect().NowPlusMillis(p(1))+" WHERE identity_id = "+p(2),
		time.Minute.Milliseconds(), targetID)
	if err != nil {
		t.Fatalf("set grace_until: %v", err)
	}
	if n, err := res.RowsAffected(); err != nil || n < 1 {
		t.Fatalf("set grace_until rows = %d (%v), want >= 1", n, err)
	}

	// First retire: exit 0, valid Identity JSON on stdout, all Stream A + Stream B state revoked.
	var ret1 api.Identity
	_, stderr := adminOK(t, &ret1, cfgPath, "identity retire", "--name", agName)
	if ret1.Id != targetID || ret1.Name != agName || ret1.Kind != api.IdentityKindAgent || ret1.Admin || ret1.RetiredAt == nil {
		t.Fatalf("unexpected first retire output: %+v", ret1)
	}
	audits := parseAuditLines(t, stderr)
	if len(audits) != 1 || audits[0]["operation"] != "retire_identity" || audits[0]["outcome"] != "ok" || audits[0]["target"] != strconv.FormatInt(targetID, 10) || audits[0]["target_name"] != agName || audits[0]["changed"] != true {
		t.Fatalf("unexpected retire audit lines: %v", audits)
	}
	fixture.AssertRetiredClean(t, x.DB, targetID, agName)
	fixture.AssertDeliveryRetired(t, x.DB, targetID, 1)

	// Second retire: idempotent exit 0, preserves retired_at, changes nothing.
	var ret2 api.Identity
	_, stderr = adminOK(t, &ret2, cfgPath, "identity retire", "--name", agName)
	if ret2.RetiredAt == nil || !time.Time(*ret1.RetiredAt).Equal(time.Time(*ret2.RetiredAt)) {
		t.Fatalf("retired_at changed on second retire: %v vs %v", ret1.RetiredAt, ret2.RetiredAt)
	}
	if audits := parseAuditLines(t, stderr); len(audits) != 1 || audits[0]["changed"] != false {
		t.Fatalf("unexpected second retire audit lines: %v", audits)
	}

	// Refusals: server identity -> conflict (identity-07, carrying the id after ViewByName); unknown identity -> not_found.
	stderr = adminRefused(t, cfgPath, "identity retire", []string{"--name", "server"}, "conflict")
	srvAudits := parseAuditLines(t, stderr)
	if len(srvAudits) != 1 || srvAudits[0]["outcome"] != "conflict" {
		t.Fatalf("retire server audit lines = %v, want 1 conflict", srvAudits)
	}
	if srvAudits[0]["target"] == "" || srvAudits[0]["target_name"] != "server" {
		t.Fatalf("retire server refusal audit missing the id or name: %v", srvAudits[0])
	}
	var liveServer int
	if err := x.DB.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM identities WHERE name = "+p(1)+" AND retired_at IS NULL", "server").Scan(&liveServer); err != nil || liveServer != 1 {
		t.Fatalf("server identity with retired_at NULL = %d (%v), want 1", liveServer, err)
	}
	adminRefused(t, cfgPath, "identity retire", []string{"--name", x.Unique("unkret")}, "not_found")
}

func TestAdmin_SecondRun(t *testing.T) {
	x := env(t)
	cfgPath := writeStoreConfig(t, x.Config, nil)

	// identity create twice -> second exits 1 naming conflict + "already taken" (proves ORA-00001/23505 -> ErrNameTaken).
	agName := x.Unique("hdup")
	adminOK(t, nil, cfgPath, "identity create", "--name", agName)
	adminRefused(t, cfgPath, "identity create", []string{"--name", agName}, "conflict", "already taken")

	// enrollment-token revoke twice -> second exits 0 and preserves revoked_at.
	var created api.CreatedEnrollmentToken
	adminOK(t, &created, cfgPath, "enrollment-token create", "--uses", "1")
	idStr := strconv.FormatInt(created.EnrollmentToken.Id, 10)
	var rev1, rev2 api.EnrollmentToken
	adminOK(t, &rev1, cfgPath, "enrollment-token revoke", "--id", idStr)
	adminOK(t, &rev2, cfgPath, "enrollment-token revoke", "--id", idStr)
	if rev1.RevokedAt == nil || rev2.RevokedAt == nil || !time.Time(*rev1.RevokedAt).Equal(time.Time(*rev2.RevokedAt)) {
		t.Fatalf("revoked_at changed on second run: %v vs %v", rev1.RevokedAt, rev2.RevokedAt)
	}

	// admins add twice -> exit 0, empty stdout, still admin with exactly 1 admin_refs row.
	agView, err := idrow.ViewByName(t.Context(), x.DB.SQL(), x.DB.Dialect(), agName)
	if err != nil {
		t.Fatalf("ViewByName(%s): %v", agName, err)
	}
	countAdminRefs := func(id int64) int64 {
		t.Helper()
		var n int64
		if err := x.DB.SQL().QueryRowContext(t.Context(),
			"SELECT count(*) FROM admin_refs WHERE identity_id = "+x.DB.Dialect().Placeholder(1), id).Scan(&n); err != nil {
			t.Fatalf("count admin_refs: %v", err)
		}
		return n
	}
	// Each twice -> exit 0, empty stdout, same state and admin_refs rows.
	for _, step := range []struct {
		cmd   string
		admin bool
		refs  int64
	}{{"admins add", true, 1}, {"admins remove", false, 0}} {
		for i := range 2 {
			adminSilent(t, cfgPath, step.cmd, agName)
			v, verr := idrow.ViewByName(t.Context(), x.DB.SQL(), x.DB.Dialect(), agName)
			if verr != nil || v.Admin() != step.admin || countAdminRefs(agView.ID()) != step.refs {
				t.Fatalf("after %s run %d: admin=%v refs=%d (err=%v)", step.cmd, i+1, v.Admin(), countAdminRefs(agView.ID()), verr)
			}
		}
	}
}

func TestAdmin_LockTimeout(t *testing.T) {
	x := env(t)
	cfgPath := writeStoreConfig(t, x.Config, nil)
	agName := x.Unique("hlkt")
	storetest.SeedIdentity(t, x, agName, access.Agent, false)

	// Hold lock_rows 'admins' FOR UPDATE in a separate transaction so the host
	// command hits ORA-30006 (Oracle) or 55P03 (Postgres) after store.LockWait.
	// Not t.Context(): it ends before cleanup's rollback, and go-ora aborts the
	// session asynchronously instead of sending a synchronous ROLLBACK.
	tx, err := x.DB.SQL().BeginTx(context.WithoutCancel(t.Context()), nil)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := locks.Acquire(t.Context(), tx, x.DB.Dialect(), "admins", store.LockWait); err != nil {
		t.Fatalf("locks.Acquire(admins): %v", err)
	}

	start := time.Now()
	code, stdout, stderr := runAdminSplit(t, "admin", "admins", "add", "--config", cfgPath, "--name", agName)
	elapsed := time.Since(start)
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback admins lock: %v", err)
	}
	if code != exitFailure || stdout != "" || !strings.Contains(stderr, "unavailable") || !strings.Contains(stderr, "(retryable)") {
		t.Fatalf("while admins lock held: code=%d elapsed=%v stdout=%q stderr=%q", code, elapsed, stdout, stderr)
	}
	if elapsed < store.LockWait/2 {
		t.Fatalf("returned too early (%v) for LockWait (%v): stderr=%q", elapsed, store.LockWait, stderr)
	}
}

func TestAdmin_SecretsOnStdoutOnly(t *testing.T) {
	x := env(t)
	cfgPath := writeStoreConfig(t, x.Config, nil)

	once := func(cmd, label, secret, stdout, stderr string) {
		t.Helper()
		if n := strings.Count(stdout, secret); n != 1 {
			t.Errorf("%s %s count on stdout = %d, want 1", cmd, label, n)
		}
		if strings.Contains(stderr, secret) {
			t.Errorf("%s %s leaked onto stderr", cmd, label)
		}
	}
	// 1. identity create: client_secret and registration_access_token once on stdout, zero on stderr.
	agName := x.Unique("hsec")
	var created api.CreatedIdentity
	stdout, stderr := adminOK(t, &created, cfgPath, "identity create", "--name", agName)
	once("identity create", "client_secret", *created.ClientSecret, stdout, stderr)
	once("identity create", "registration_access_token", *created.RegistrationAccessToken, stdout, stderr)

	// 2. identity reset-credential: enrollment_token once on stdout, zero on stderr.
	var resetRes api.ResetCredentialResult
	stdout, stderr = adminOK(t, &resetRes, cfgPath, "identity reset-credential", "--name", agName)
	once("reset-credential", "token", *resetRes.EnrollmentToken, stdout, stderr)

	// 3. enrollment-token create: token once on stdout, zero on stderr.
	var tokRes api.CreatedEnrollmentToken
	stdout, stderr = adminOK(t, &tokRes, cfgPath, "enrollment-token create", "--uses", "2")
	once("enrollment-token create", "token", tokRes.Token, stdout, stderr)
}

func TestRule_log_05_HostActions(t *testing.T) {
	x := env(t)
	cfgPath := writeStoreConfig(t, x.Config, nil)

	checkAudit := func(t *testing.T, stderr, wantOp, wantTarget, wantOutcome string) {
		t.Helper()
		audits := parseAuditLines(t, stderr)
		if len(audits) != 1 {
			t.Fatalf("audit lines = %d, want 1 (stderr=%q)", len(audits), stderr)
		}
		a := audits[0]
		if a["level"] != "info" || a["actor"] != "host" || a["operation"] != wantOp || a["outcome"] != wantOutcome {
			t.Fatalf("unexpected audit line: %v (want op=%s outcome=%s)", a, wantOp, wantOutcome)
		}
		// A command on an existing identity names it in target_name.
		name := map[string]string{"create_identity": "target_name", "reset_credential": "target_name", "add_admin": "target_name", "remove_admin": "target_name", "retire_identity": "target_name"}[wantOp]
		if name == "" {
			name = "target"
		} else if target, _ := a["target"].(string); (target == "") != (wantOutcome == "not_found" || (wantOp == "create_identity" && wantOutcome != "ok")) {
			t.Fatalf("audit target = %q for outcome %s, want the id of a resolved identity only", target, wantOutcome)
		}
		if wantTarget != "" && a[name] != wantTarget {
			t.Fatalf("audit %s = %v, want %q", name, a[name], wantTarget)
		}
		if _, ok := a["os_uid"]; !ok {
			t.Fatalf("audit line missing os_uid: %v", a)
		}
	}

	ok := func(out any, wantOp, wantTarget, cmd string, more ...string) {
		t.Helper()
		_, stderr := adminOK(t, out, cfgPath, cmd, more...)
		checkAudit(t, stderr, wantOp, wantTarget, "ok")
	}
	refused := func(wantOp, wantTarget, wantOutcome, cmd string, more ...string) {
		t.Helper()
		checkAudit(t, adminRefused(t, cfgPath, cmd, more), wantOp, wantTarget, wantOutcome)
	}

	agName := x.Unique("haud")
	// 1. create_identity (ok + conflict refusal).
	ok(nil, "create_identity", agName, "identity create", "--name", agName)
	refused("create_identity", agName, "conflict", "identity create", "--name", agName)

	// 2. reset_credential (ok).
	ok(nil, "reset_credential", agName, "identity reset-credential", "--name", agName)

	// 3. create_enrollment_token (ok).
	var tok api.CreatedEnrollmentToken
	_, stderr := adminOK(t, &tok, cfgPath, "enrollment-token create", "--uses", "1")
	tokID := strconv.FormatInt(tok.EnrollmentToken.Id, 10)
	checkAudit(t, stderr, "create_enrollment_token", tokID, "ok")

	// 4. revoke_enrollment_token (ok).
	ok(nil, "revoke_enrollment_token", tokID, "enrollment-token revoke", "--id", tokID)

	// 5. add_admin & remove_admin (ok).
	ok(nil, "add_admin", agName, "admins add", "--name", agName)
	ok(nil, "remove_admin", agName, "admins remove", "--name", agName)

	// 6. retire_identity (ok + server conflict + unknown not_found).
	ok(nil, "retire_identity", agName, "identity retire", "--name", agName)
	refused("retire_identity", "server", "conflict", "identity retire", "--name", "server")
	unkName := x.Unique("haudunk")
	refused("retire_identity", unkName, "not_found", "identity retire", "--name", unkName)

	// 7. enrollment-token list is read-only: writes zero audit lines.
	_, stderr = adminOK(t, nil, cfgPath, "enrollment-token list")
	if audits := parseAuditLines(t, stderr); len(audits) != 0 {
		t.Fatalf("read-only enrollment-token list emitted %d audit lines: %v", len(audits), audits)
	}
}
