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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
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
	code, stdout, stderr := runAdminSplit(t, "admin", "identity", "create", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("identity create exit %d: stderr=%s", code, stderr)
	}
	var created api.CreatedIdentity
	if err := json.Unmarshal([]byte(stdout), &created); err != nil {
		t.Fatalf("parse CreatedIdentity %q: %v", stdout, err)
	}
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
	code, stdout, stderr = runAdminSplit(t, "admin", "identity", "create", "--config", cfgPath, "--name", jwtName, "--scope", scName, "--jwks-file", jwksPath)
	if code != exitOK {
		t.Fatalf("identity create --scope --jwks-file exit %d: stderr=%s", code, stderr)
	}
	var createdJWT api.CreatedIdentity
	if err := json.Unmarshal([]byte(stdout), &createdJWT); err != nil {
		t.Fatalf("parse JWT CreatedIdentity %q: %v", stdout, err)
	}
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
	code, stdout, stderr = runAdminSplit(t, "admin", "identity", "create", "--config", cfgPath, "--name", x.Unique("hunk"), "--scope", unkScope)
	if code != exitFailure || stdout != "" || !strings.Contains(stderr, "not_found") || !strings.Contains(stderr, unkScope) {
		t.Fatalf("unknown scope: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// 3. admin identity reset-credential revokes old token and prints single-use enrollment token.
	code, stdout, stderr = runAdminSplit(t, "admin", "identity", "reset-credential", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("reset-credential exit %d: stderr=%s", code, stderr)
	}
	var resetRes api.ResetCredentialResult
	if err := json.Unmarshal([]byte(stdout), &resetRes); err != nil {
		t.Fatalf("parse ResetCredentialResult %q: %v", stdout, err)
	}
	if resetRes.EnrollmentToken == nil || *resetRes.EnrollmentToken == "" || resetRes.ExpiresAt == nil {
		t.Fatalf("unexpected ResetCredentialResult: %+v", resetRes)
	}
	if st := apiGET(t, addr, "/v1/whoami", bearer); st != http.StatusUnauthorized {
		t.Fatalf("whoami after host reset-credential = %d, want 401", st)
	}
	// Resetting server identity -> exit 1 conflict.
	code, stdout, stderr = runAdminSplit(t, "admin", "identity", "reset-credential", "--config", cfgPath, "--name", "server")
	if code != exitFailure || stdout != "" || !strings.Contains(stderr, "conflict") {
		t.Fatalf("reset server: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// 4. admin enrollment-token create with flags + unknown scope refusal.
	lbl := x.Unique("hlbl")
	bindName := x.Unique("hbind")
	code, stdout, stderr = runAdminSplit(t, "admin", "enrollment-token", "create",
		"--config", cfgPath, "--uses", "3", "--expires-in", "300", "--label", lbl, "--identity-name", bindName, "--scope", scName)
	if code != exitOK {
		t.Fatalf("enrollment-token create exit %d: stderr=%s", code, stderr)
	}
	var createdTok api.CreatedEnrollmentToken
	if err := json.Unmarshal([]byte(stdout), &createdTok); err != nil {
		t.Fatalf("parse CreatedEnrollmentToken %q: %v", stdout, err)
	}
	if createdTok.Token == "" || createdTok.EnrollmentToken.UsesLeft != 3 ||
		createdTok.EnrollmentToken.Label == nil || *createdTok.EnrollmentToken.Label != lbl ||
		createdTok.EnrollmentToken.IdentityName == nil || *createdTok.EnrollmentToken.IdentityName != bindName ||
		createdTok.EnrollmentToken.Scope == nil || *createdTok.EnrollmentToken.Scope != scID {
		t.Fatalf("unexpected CreatedEnrollmentToken: %+v", createdTok)
	}
	code, stdout, stderr = runAdminSplit(t, "admin", "enrollment-token", "create", "--config", cfgPath, "--uses", "1", "--scope", unkScope)
	if code != exitFailure || stdout != "" || !strings.Contains(stderr, "not_found") || !strings.Contains(stderr, unkScope) {
		t.Fatalf("enrollment-token create unknown scope: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// 5. admin enrollment-token revoke + unknown id refusal.
	tokIDStr := strconv.FormatInt(createdTok.EnrollmentToken.Id, 10)
	code, stdout, stderr = runAdminSplit(t, "admin", "enrollment-token", "revoke", "--config", cfgPath, "--id", tokIDStr)
	if code != exitOK {
		t.Fatalf("enrollment-token revoke exit %d: stderr=%s", code, stderr)
	}
	var revokedTok api.EnrollmentToken
	if err := json.Unmarshal([]byte(stdout), &revokedTok); err != nil {
		t.Fatalf("parse revoked EnrollmentToken %q: %v", stdout, err)
	}
	if revokedTok.Id != createdTok.EnrollmentToken.Id || revokedTok.RevokedAt == nil {
		t.Fatalf("unexpected revoked token: %+v", revokedTok)
	}
	code, stdout, stderr = runAdminSplit(t, "admin", "enrollment-token", "revoke", "--config", cfgPath, "--id", "999999999")
	if code != exitFailure || stdout != "" || !strings.Contains(stderr, "not_found") {
		t.Fatalf("revoke unknown id: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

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
	code, stdout, stderr = runAdminSplit(t, "admin", "enrollment-token", "list", "--config", cfgPath)
	if code != exitOK {
		t.Fatalf("enrollment-token list exit %d: stderr=%s", code, stderr)
	}
	var page api.EnrollmentTokenPage
	if err := json.Unmarshal([]byte(stdout), &page); err != nil {
		t.Fatalf("parse EnrollmentTokenPage: %v", err)
	}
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
	code, stdout, stderr = runAdminSplit(t, "admin", "admins", "add", "--config", cfgPath, "--name", agName)
	if code != exitOK || stdout != "" {
		t.Fatalf("admins add: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	v, err := idrow.ViewByName(t.Context(), x.DB.SQL(), x.DB.Dialect(), agName)
	if err != nil || !v.Admin() {
		t.Fatalf("after admins add: view=(%v, %v), want admin=true", v, err)
	}
	code, stdout, stderr = runAdminSplit(t, "admin", "admins", "remove", "--config", cfgPath, "--name", agName)
	if code != exitOK || stdout != "" {
		t.Fatalf("admins remove: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	v, err = idrow.ViewByName(t.Context(), x.DB.SQL(), x.DB.Dialect(), agName)
	if err != nil || v.Admin() {
		t.Fatalf("after admins remove: view=(%v, %v), want admin=false", v, err)
	}
	// Scoped identity cannot be admin -> conflict.
	code, stdout, stderr = runAdminSplit(t, "admin", "admins", "add", "--config", cfgPath, "--name", jwtName)
	if code != exitFailure || stdout != "" || !strings.Contains(stderr, "conflict") {
		t.Fatalf("admins add scoped: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	// Server identity cannot be admin -> conflict.
	code, stdout, stderr = runAdminSplit(t, "admin", "admins", "add", "--config", cfgPath, "--name", "server")
	if code != exitFailure || stdout != "" || !strings.Contains(stderr, "conflict") {
		t.Fatalf("admins add server: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	// Unknown identity on admins add & admins remove -> exit 1 not_found.
	unkName := x.Unique("unkid")
	for _, verb := range []string{"add", "remove"} {
		code, stdout, stderr = runAdminSplit(t, "admin", "admins", verb, "--config", cfgPath, "--name", unkName)
		if code != exitFailure || stdout != "" || !strings.Contains(stderr, "not_found") {
			t.Fatalf("admins %s unknown: code=%d stdout=%q stderr=%q", verb, code, stdout, stderr)
		}
	}

	// 8. CheckStartup refusal: connecting as schema owner exits 1 with start check and modifies nothing.
	badCfg := writeStoreConfig(t, x.ExtraOwner(t, 1).Login, nil)
	code, stdout, stderr = runAdminSplit(t, "admin", "enrollment-token", "list", "--config", badCfg)
	if code != exitFailure || stdout != "" || !strings.Contains(stderr, "start check") {
		t.Fatalf("CheckStartup refusal: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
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
	cnt, err := ids.LiveAdminCount(t.Context(), x.DB.SQL())
	if err != nil || cnt != 1 {
		t.Fatalf("LiveAdminCount = (%d, %v), want 1", cnt, err)
	}

	code, stdout, stderr := runAdminSplit(t, "admin", "admins", "remove", "--config", cfgPath, "--name", soleName)
	if code != exitOK || stdout != "" {
		t.Fatalf("host admins remove of last live admin: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	cnt, err = ids.LiveAdminCount(t.Context(), x.DB.SQL())
	if err != nil || cnt != 0 {
		t.Fatalf("LiveAdminCount after host remove = (%d, %v), want 0", cnt, err)
	}

	// Zero-admin recovery: host admins add restores an administrator without any API token.
	code, stdout, stderr = runAdminSplit(t, "admin", "admins", "add", "--config", cfgPath, "--name", soleName)
	if code != exitOK || stdout != "" {
		t.Fatalf("zero-admin recovery admins add: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	cnt, err = ids.LiveAdminCount(t.Context(), x.DB.SQL())
	if err != nil || cnt != 1 {
		t.Fatalf("LiveAdminCount after recovery = (%d, %v), want 1", cnt, err)
	}

	// Host identity retire of the LAST live administrator must also succeed
	// (identity-43 host exemption), clear admin=false, and leave zero live admins.
	recName := x.Unique("recadm")
	storetest.SeedIdentity(t, x, recName, access.Agent, false)
	code, stdout, stderr = runAdminSplit(t, "admin", "identity", "retire", "--config", cfgPath, "--name", soleName)
	if code != exitOK {
		t.Fatalf("host identity retire of last live admin: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	var retired api.Identity
	if err := json.Unmarshal([]byte(stdout), &retired); err != nil {
		t.Fatalf("parse retired Identity %q: %v", stdout, err)
	}
	if retired.Name != soleName || retired.Admin || retired.RetiredAt == nil {
		t.Fatalf("unexpected retired sole admin: %+v", retired)
	}
	cnt, err = ids.LiveAdminCount(t.Context(), x.DB.SQL())
	if err != nil || cnt != 0 {
		t.Fatalf("LiveAdminCount after host retire = (%d, %v), want 0", cnt, err)
	}

	// Zero-admin recovery after retiring last admin: host admins add restores an administrator.
	code, stdout, stderr = runAdminSplit(t, "admin", "admins", "add", "--config", cfgPath, "--name", recName)
	if code != exitOK || stdout != "" {
		t.Fatalf("zero-admin recovery after retire: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	cnt, err = ids.LiveAdminCount(t.Context(), x.DB.SQL())
	if err != nil || cnt != 1 {
		t.Fatalf("LiveAdminCount after retire recovery = (%d, %v), want 1", cnt, err)
	}
}

func TestAdmin_WhileServing(t *testing.T) {
	x := env(t)
	cfgPath := writeStoreConfig(t, x.Config, nil)
	addr := startServingReplica(t, cfgPath)

	// Create an agent via host CLI and obtain a live bearer token from the serving replica.
	agName := x.Unique("wserv")
	code, stdout, stderr := runAdminSplit(t, "admin", "identity", "create", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("identity create exit %d: %s", code, stderr)
	}
	var created api.CreatedIdentity
	if err := json.Unmarshal([]byte(stdout), &created); err != nil {
		t.Fatal(err)
	}
	bearer := issueOAuthToken(t, addr, agName, *created.ClientSecret)

	// Not an admin yet -> admin endpoint answers 403 forbidden.
	if st := apiGET(t, addr, "/v1/enrollment-tokens", bearer); st != http.StatusForbidden {
		t.Fatalf("before admins add: GET /v1/enrollment-tokens = %d, want 403", st)
	}

	// Host admins add -> next request on the SAME serving replica succeeds (200 OK).
	if code, _, stderr := runAdminSplit(t, "admin", "admins", "add", "--config", cfgPath, "--name", agName); code != exitOK {
		t.Fatalf("admins add exit %d: %s", code, stderr)
	}
	if st := apiGET(t, addr, "/v1/enrollment-tokens", bearer); st != http.StatusOK {
		t.Fatalf("after admins add: GET /v1/enrollment-tokens = %d, want 200", st)
	}

	// Host admins remove -> next request on the SAME serving replica is 403 forbidden.
	if code, _, stderr := runAdminSplit(t, "admin", "admins", "remove", "--config", cfgPath, "--name", agName); code != exitOK {
		t.Fatalf("admins remove exit %d: %s", code, stderr)
	}
	if st := apiGET(t, addr, "/v1/enrollment-tokens", bearer); st != http.StatusForbidden {
		t.Fatalf("after admins remove: GET /v1/enrollment-tokens = %d, want 403", st)
	}

	// Host reset-credential -> next request with the existing bearer token is 401 unauthenticated.
	if code, _, stderr := runAdminSplit(t, "admin", "identity", "reset-credential", "--config", cfgPath, "--name", agName); code != exitOK {
		t.Fatalf("reset-credential exit %d: %s", code, stderr)
	}
	if st := apiGET(t, addr, "/v1/whoami", bearer); st != http.StatusUnauthorized {
		t.Fatalf("after reset-credential: GET /v1/whoami = %d, want 401", st)
	}

	// Host identity retire -> revokes bearer token and closes open sessions on
	// the live replica immediately on the next request.
	retName := x.Unique("wservret")
	code, stdout, stderr = runAdminSplit(t, "admin", "identity", "create", "--config", cfgPath, "--name", retName)
	if code != exitOK {
		t.Fatalf("identity create for retire exit %d: %s", code, stderr)
	}
	var retCreated api.CreatedIdentity
	if err := json.Unmarshal([]byte(stdout), &retCreated); err != nil {
		t.Fatal(err)
	}
	retBearer := issueOAuthToken(t, addr, retName, *retCreated.ClientSecret)
	if st := apiGET(t, addr, "/v1/whoami", retBearer); st != http.StatusOK {
		t.Fatalf("before retire: GET /v1/whoami = %d, want 200", st)
	}
	// Open a session on the live replica so host retire must close it via OnRetire.
	openSession(t, addr, retBearer, "host-retire")

	if code, _, stderr := runAdminSplit(t, "admin", "identity", "retire", "--config", cfgPath, "--name", retName); code != exitOK {
		t.Fatalf("identity retire exit %d: %s", code, stderr)
	}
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
	code, stdout, stderr := runAdminSplit(t, "admin", "identity", "create", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("identity create exit %d: %s", code, stderr)
	}
	var created api.CreatedIdentity
	if err := json.Unmarshal([]byte(stdout), &created); err != nil {
		t.Fatal(err)
	}
	targetID := created.Identity.Id

	// Obtain a live bearer token, open a session (subscribing to inbox), and issue a bound enrollment token.
	bearer := issueOAuthToken(t, addr, agName, *created.ClientSecret)
	openSession(t, addr, bearer, "retire-full")
	code, tokOut, stderr := runAdminSplit(t, "admin", "enrollment-token", "create", "--config", cfgPath, "--uses", "1", "--identity-name", agName)
	if code != exitOK {
		t.Fatalf("bound enroll token create exit %d: %s", code, stderr)
	}
	var boundTok api.CreatedEnrollmentToken
	if err := json.Unmarshal([]byte(tokOut), &boundTok); err != nil {
		t.Fatal(err)
	}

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

	// First retire: exit 0, valid Identity JSON on stdout, all Stream A + Stream B state revoked.
	code, out1, stderr := runAdminSplit(t, "admin", "identity", "retire", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("first identity retire exit %d: %s", code, stderr)
	}
	var ret1 api.Identity
	if err := json.Unmarshal([]byte(out1), &ret1); err != nil {
		t.Fatalf("parse Identity %q: %v", out1, err)
	}
	if ret1.Id != targetID || ret1.Name != agName || ret1.Kind != api.IdentityKindAgent || ret1.Admin || ret1.RetiredAt == nil {
		t.Fatalf("unexpected first retire output: %+v", ret1)
	}
	audits := parseAuditLines(t, stderr)
	if len(audits) != 1 || audits[0]["operation"] != "retire_identity" || audits[0]["outcome"] != "ok" || audits[0]["target"] != strconv.FormatInt(targetID, 10) || audits[0]["target_name"] != agName {
		t.Fatalf("unexpected retire audit lines: %v", audits)
	}

	for label, q := range map[string]string{
		"credentials":   "SELECT count(*) FROM credentials WHERE identity_id = " + p(1) + " AND revoked_at IS NULL",
		"reg_tokens":    "SELECT count(*) FROM reg_tokens WHERE identity_id = " + p(1) + " AND revoked_at IS NULL",
		"server_tokens": "SELECT count(*) FROM server_tokens WHERE identity_id = " + p(1),
		"sessions":      "SELECT count(*) FROM sessions WHERE identity_id = " + p(1) + " AND closed_at IS NULL",
		"subscriptions": "SELECT count(*) FROM subscriptions WHERE identity_id = " + p(1),
		"live_inbox":    "SELECT count(*) FROM channels WHERE owner_id = " + p(1) + " AND kind = 'inbox' AND live_name IS NOT NULL",
	} {
		if n := countQuery(q, targetID); n != 0 {
			t.Errorf("post-retire %s count = %d, want 0", label, n)
		}
	}
	if n := countQuery("SELECT count(*) FROM enroll_tokens WHERE id = "+p(1)+" AND revoked_at IS NULL", boundTok.EnrollmentToken.Id); n != 0 {
		t.Errorf("post-retire unrevoked bound enroll token count = %d, want 0", n)
	}

	// Second retire: idempotent exit 0, preserves retired_at.
	code, out2, stderr := runAdminSplit(t, "admin", "identity", "retire", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("second identity retire exit %d: %s", code, stderr)
	}
	var ret2 api.Identity
	if err := json.Unmarshal([]byte(out2), &ret2); err != nil {
		t.Fatalf("parse second Identity %q: %v", out2, err)
	}
	if ret2.RetiredAt == nil || !time.Time(*ret1.RetiredAt).Equal(time.Time(*ret2.RetiredAt)) {
		t.Fatalf("retired_at changed on second retire: %v vs %v", ret1.RetiredAt, ret2.RetiredAt)
	}

	// Refusals: server identity -> conflict (identity-07, carrying the id after ViewByName); unknown identity -> not_found.
	code, stdout, stderr = runAdminSplit(t, "admin", "identity", "retire", "--config", cfgPath, "--name", "server")
	if code != exitFailure || stdout != "" || !strings.Contains(stderr, "conflict") {
		t.Fatalf("retire server: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	srvAudits := parseAuditLines(t, stderr)
	if len(srvAudits) != 1 || srvAudits[0]["outcome"] != "conflict" {
		t.Fatalf("retire server audit lines = %v, want 1 conflict", srvAudits)
	}
	if srvAudits[0]["target"] == "" || srvAudits[0]["target_name"] != "server" {
		t.Fatalf("retire server refusal audit missing the id or name: %v", srvAudits[0])
	}
	code, stdout, stderr = runAdminSplit(t, "admin", "identity", "retire", "--config", cfgPath, "--name", x.Unique("unkret"))
	if code != exitFailure || stdout != "" || !strings.Contains(stderr, "not_found") {
		t.Fatalf("retire unknown: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestAdmin_SecondRun(t *testing.T) {
	x := env(t)
	cfgPath := writeStoreConfig(t, x.Config, nil)

	// identity create twice -> second exits 1 naming conflict + "already taken" (proves ORA-00001/23505 -> ErrNameTaken).
	agName := x.Unique("hdup")
	if code, _, stderr := runAdminSplit(t, "admin", "identity", "create", "--config", cfgPath, "--name", agName); code != exitOK {
		t.Fatalf("first identity create exit %d: %s", code, stderr)
	}
	if code, stdout, stderr := runAdminSplit(t, "admin", "identity", "create", "--config", cfgPath, "--name", agName); code != exitFailure || stdout != "" || !strings.Contains(stderr, "conflict") || !strings.Contains(stderr, "already taken") {
		t.Fatalf("second identity create: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}

	// enrollment-token revoke twice -> second exits 0 and preserves revoked_at.
	code, stdout, stderr := runAdminSplit(t, "admin", "enrollment-token", "create", "--config", cfgPath, "--uses", "1")
	if code != exitOK {
		t.Fatalf("enrollment-token create exit %d: %s", code, stderr)
	}
	var created api.CreatedEnrollmentToken
	if err := json.Unmarshal([]byte(stdout), &created); err != nil {
		t.Fatal(err)
	}
	idStr := strconv.FormatInt(created.EnrollmentToken.Id, 10)
	code, out1, stderr := runAdminSplit(t, "admin", "enrollment-token", "revoke", "--config", cfgPath, "--id", idStr)
	if code != exitOK {
		t.Fatalf("first revoke exit %d: %s", code, stderr)
	}
	var rev1, rev2 api.EnrollmentToken
	if err := json.Unmarshal([]byte(out1), &rev1); err != nil {
		t.Fatal(err)
	}
	code, out2, stderr := runAdminSplit(t, "admin", "enrollment-token", "revoke", "--config", cfgPath, "--id", idStr)
	if code != exitOK {
		t.Fatalf("second revoke exit %d: %s", code, stderr)
	}
	if err := json.Unmarshal([]byte(out2), &rev2); err != nil {
		t.Fatal(err)
	}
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
	for i := range 2 {
		code, stdout, stderr := runAdminSplit(t, "admin", "admins", "add", "--config", cfgPath, "--name", agName)
		if code != exitOK || stdout != "" {
			t.Fatalf("admins add run %d: code=%d stdout=%q stderr=%q", i+1, code, stdout, stderr)
		}
		v, verr := idrow.ViewByName(t.Context(), x.DB.SQL(), x.DB.Dialect(), agName)
		if verr != nil || !v.Admin() || countAdminRefs(agView.ID()) != 1 {
			t.Fatalf("after admins add run %d: admin=%v refs=%d (err=%v)", i+1, v.Admin(), countAdminRefs(agView.ID()), verr)
		}
	}

	// admins remove twice -> exit 0, empty stdout, still non-admin with 0 admin_refs rows.
	for i := range 2 {
		code, stdout, stderr := runAdminSplit(t, "admin", "admins", "remove", "--config", cfgPath, "--name", agName)
		if code != exitOK || stdout != "" {
			t.Fatalf("admins remove run %d: code=%d stdout=%q stderr=%q", i+1, code, stdout, stderr)
		}
		v, verr := idrow.ViewByName(t.Context(), x.DB.SQL(), x.DB.Dialect(), agName)
		if verr != nil || v.Admin() || countAdminRefs(agView.ID()) != 0 {
			t.Fatalf("after admins remove run %d: admin=%v refs=%d (err=%v)", i+1, v.Admin(), countAdminRefs(agView.ID()), verr)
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

	// 1. identity create: client_secret and registration_access_token once on stdout, zero on stderr.
	agName := x.Unique("hsec")
	code, stdout, stderr := runAdminSplit(t, "admin", "identity", "create", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("identity create exit %d: %s", code, stderr)
	}
	var created api.CreatedIdentity
	if err := json.Unmarshal([]byte(stdout), &created); err != nil {
		t.Fatal(err)
	}
	for label, sec := range map[string]string{
		"client_secret":             *created.ClientSecret,
		"registration_access_token": *created.RegistrationAccessToken,
	} {
		if strings.Count(stdout, sec) != 1 {
			t.Errorf("identity create %s count on stdout = %d, want 1", label, strings.Count(stdout, sec))
		}
		if strings.Contains(stderr, sec) {
			t.Errorf("identity create %s leaked onto stderr", label)
		}
	}

	// 2. identity reset-credential: enrollment_token once on stdout, zero on stderr.
	code, stdout, stderr = runAdminSplit(t, "admin", "identity", "reset-credential", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("reset-credential exit %d: %s", code, stderr)
	}
	var resetRes api.ResetCredentialResult
	if err := json.Unmarshal([]byte(stdout), &resetRes); err != nil {
		t.Fatal(err)
	}
	if strings.Count(stdout, *resetRes.EnrollmentToken) != 1 {
		t.Errorf("reset-credential token count on stdout = %d, want 1", strings.Count(stdout, *resetRes.EnrollmentToken))
	}
	if strings.Contains(stderr, *resetRes.EnrollmentToken) {
		t.Errorf("reset-credential token leaked onto stderr")
	}

	// 3. enrollment-token create: token once on stdout, zero on stderr.
	code, stdout, stderr = runAdminSplit(t, "admin", "enrollment-token", "create", "--config", cfgPath, "--uses", "2")
	if code != exitOK {
		t.Fatalf("enrollment-token create exit %d: %s", code, stderr)
	}
	var tokRes api.CreatedEnrollmentToken
	if err := json.Unmarshal([]byte(stdout), &tokRes); err != nil {
		t.Fatal(err)
	}
	if strings.Count(stdout, tokRes.Token) != 1 {
		t.Errorf("enrollment-token create token count on stdout = %d, want 1", strings.Count(stdout, tokRes.Token))
	}
	if strings.Contains(stderr, tokRes.Token) {
		t.Errorf("enrollment-token create token leaked onto stderr")
	}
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
		name := map[string]string{"reset_credential": "target_name", "add_admin": "target_name", "remove_admin": "target_name", "retire_identity": "target_name"}[wantOp]
		if name == "" {
			name = "target"
		} else if target, _ := a["target"].(string); (target == "") != (wantOutcome == "not_found") {
			t.Fatalf("audit target = %q for outcome %s, want the id of a resolved identity only", target, wantOutcome)
		}
		if wantTarget != "" && a[name] != wantTarget {
			t.Fatalf("audit %s = %v, want %q", name, a[name], wantTarget)
		}
		if _, ok := a["os_uid"]; !ok {
			t.Fatalf("audit line missing os_uid: %v", a)
		}
	}

	agName := x.Unique("haud")
	// 1. create_identity (ok + conflict refusal).
	code, _, stderr := runAdminSplit(t, "admin", "identity", "create", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("identity create exit %d: %s", code, stderr)
	}
	checkAudit(t, stderr, "create_identity", agName, "ok")

	code, _, stderr = runAdminSplit(t, "admin", "identity", "create", "--config", cfgPath, "--name", agName)
	if code != exitFailure {
		t.Fatalf("duplicate identity create exit %d, want 1", code)
	}
	checkAudit(t, stderr, "create_identity", agName, "conflict")

	// 2. reset_credential (ok).
	code, _, stderr = runAdminSplit(t, "admin", "identity", "reset-credential", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("reset-credential exit %d: %s", code, stderr)
	}
	checkAudit(t, stderr, "reset_credential", agName, "ok")

	// 3. create_enrollment_token (ok).
	code, stdout, stderr := runAdminSplit(t, "admin", "enrollment-token", "create", "--config", cfgPath, "--uses", "1")
	if code != exitOK {
		t.Fatalf("enrollment-token create exit %d: %s", code, stderr)
	}
	var tok api.CreatedEnrollmentToken
	if err := json.Unmarshal([]byte(stdout), &tok); err != nil {
		t.Fatal(err)
	}
	tokID := strconv.FormatInt(tok.EnrollmentToken.Id, 10)
	checkAudit(t, stderr, "create_enrollment_token", tokID, "ok")

	// 4. revoke_enrollment_token (ok).
	code, _, stderr = runAdminSplit(t, "admin", "enrollment-token", "revoke", "--config", cfgPath, "--id", tokID)
	if code != exitOK {
		t.Fatalf("enrollment-token revoke exit %d: %s", code, stderr)
	}
	checkAudit(t, stderr, "revoke_enrollment_token", tokID, "ok")

	// 5. add_admin & remove_admin (ok).
	code, _, stderr = runAdminSplit(t, "admin", "admins", "add", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("admins add exit %d: %s", code, stderr)
	}
	checkAudit(t, stderr, "add_admin", agName, "ok")

	code, _, stderr = runAdminSplit(t, "admin", "admins", "remove", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("admins remove exit %d: %s", code, stderr)
	}
	checkAudit(t, stderr, "remove_admin", agName, "ok")

	// 6. retire_identity (ok + server conflict + unknown not_found).
	code, _, stderr = runAdminSplit(t, "admin", "identity", "retire", "--config", cfgPath, "--name", agName)
	if code != exitOK {
		t.Fatalf("identity retire exit %d: %s", code, stderr)
	}
	checkAudit(t, stderr, "retire_identity", agName, "ok")

	code, _, stderr = runAdminSplit(t, "admin", "identity", "retire", "--config", cfgPath, "--name", "server")
	if code != exitFailure {
		t.Fatalf("retire server exit %d, want 1", code)
	}
	checkAudit(t, stderr, "retire_identity", "server", "conflict")

	unkName := x.Unique("haudunk")
	code, _, stderr = runAdminSplit(t, "admin", "identity", "retire", "--config", cfgPath, "--name", unkName)
	if code != exitFailure {
		t.Fatalf("retire unknown exit %d, want 1", code)
	}
	checkAudit(t, stderr, "retire_identity", unkName, "not_found")

	// 7. enrollment-token list is read-only: writes zero audit lines.
	code, _, stderr = runAdminSplit(t, "admin", "enrollment-token", "list", "--config", cfgPath)
	if code != exitOK {
		t.Fatalf("enrollment-token list exit %d: %s", code, stderr)
	}
	if audits := parseAuditLines(t, stderr); len(audits) != 0 {
		t.Fatalf("read-only enrollment-token list emitted %d audit lines: %v", len(audits), audits)
	}
}
