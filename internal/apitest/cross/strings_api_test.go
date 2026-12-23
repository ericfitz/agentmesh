//go:build apitest

package cross

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/identities"
)

func expectValidation(t *testing.T, in *apitest.Instance, label string, st int, raw []byte) {
	t.Helper()
	code, retryable, _, err := in.TryProblem(raw)
	if st != http.StatusBadRequest || err != nil || code != string(problem.ValidationFailed) || retryable {
		t.Fatalf("%s: got HTTP %d code=%q retryable=%v err=%v, want 400 validation retryable=false", label, st, code, retryable, err)
	}
}

func TestRule_glossary_01_NoNul(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	ag := fixture.NewAgent(t, in.Env)
	chID := fixture.NewChannel(t, in.Env, ag)

	st, raw := in.Do(t, "POST", messagesPath(chID), &ag, "{\"content\":\"\xff\"}")
	expectValidation(t, in, "malformed UTF-8", st, raw)

	// Stream A (identity): NUL in createIdentity jwks kid and createEnrollmentToken label.
	st, raw = in.Do(t, http.MethodPost, "/v1/identities", &adm, map[string]any{
		"name":                       in.Env.Unique("nulid"),
		"kind":                       "agent",
		"token_endpoint_auth_method": authMethodJWT,
		"jwks":                       map[string]any{"keys": []any{ed25519JWK(t, "k\x001")}},
	})
	expectValidation(t, in, "identity/createIdentity kid NUL", st, raw)

	st, raw = in.Do(t, http.MethodPost, "/v1/enrollment-tokens", &adm, map[string]any{
		"uses":  1,
		"label": "a\x00b",
	})
	expectValidation(t, in, "identity/createEnrollmentToken label NUL", st, raw)

	// Stream B (chat): NUL in sendMessage subject and content.
	msgPath := fmt.Sprintf("/v1/channels/%d/messages", chID)
	st, raw = in.Do(t, http.MethodPost, msgPath, &ag, map[string]any{"content": "ok", "subject": "a\x00b"})
	expectValidation(t, in, "chat/sendMessage subject NUL", st, raw)

	st, raw = in.Do(t, http.MethodPost, msgPath, &ag, map[string]any{"content": "hi\x00there"})
	expectValidation(t, in, "chat/sendMessage content NUL", st, raw)

	// Stream B (delivery): NUL in openSession hint.
	st, raw = in.Do(t, http.MethodPost, "/v1/sessions", &ag, map[string]any{"hint": "a\x00b"})
	expectValidation(t, in, "delivery/openSession hint NUL", st, raw)
}

func TestRule_glossary_02_Lines(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	ag := fixture.NewAgent(t, in.Env)
	chID := fixture.NewChannel(t, in.Env, ag)
	msgPath := fmt.Sprintf("/v1/channels/%d/messages", chID)

	// Stream A (identity): control characters in createIdentity jwks kid and createEnrollmentToken label.
	for _, bad := range []string{"k\n1", "k\x1b1", "k\x7f1"} {
		st, raw := in.Do(t, http.MethodPost, "/v1/identities", &adm, map[string]any{
			"name":                       in.Env.Unique("linid"),
			"kind":                       "agent",
			"token_endpoint_auth_method": authMethodJWT,
			"jwks":                       map[string]any{"keys": []any{ed25519JWK(t, bad)}},
		})
		expectValidation(t, in, fmt.Sprintf("identity/createIdentity kid %q", bad), st, raw)
	}
	st, raw := in.Do(t, http.MethodPost, "/v1/enrollment-tokens", &adm, map[string]any{"uses": 1, "label": "a\nb"})
	expectValidation(t, in, "identity/createEnrollmentToken label LF", st, raw)

	// Stream B (chat): C0, C1, line separator, and bidi override refused in subject and metadata.
	for label, bad := range map[string]string{
		"LF":        "a\nb",
		"ESC":       "a\x1bb",
		"C1_NEL":    "a\u0085b",
		"LSEP":      "a\u2028b",
		"ALM":       "a\u061cb",
		"PSEP":      "a\u2029b",
		"LRI":       "a\u2066b",
		"RLI":       "a\u2067b",
		"FSI":       "a\u2068b",
		"PDI":       "a\u2069b",
		"BIDI_RLO":  "a\u202eb",
		"BIDI_MARK": "a\u200eb",
	} {
		st, raw := in.Do(t, http.MethodPost, msgPath, &ag, map[string]any{"content": "ok", "subject": bad})
		expectValidation(t, in, "chat/sendMessage subject "+label, st, raw)
		st, raw = in.Do(t, http.MethodPost, msgPath, &ag, map[string]any{"content": "ok", "metadata": map[string]string{"k": bad}})
		expectValidation(t, in, "chat/sendMessage metadata "+label, st, raw)
	}
	// Positive control: multi-line content (glossary-05) and ZWJ emoji in subject (glossary-02) succeed.
	zwjSubject := "deploy \U0001F469\u200D\U0001F4BB ok"
	var receipt api.SendResult
	if st := in.JSON(t, http.MethodPost, msgPath, &ag, map[string]any{"content": "line1\n\tline2", "subject": zwjSubject}, &receipt); st != http.StatusCreated {
		t.Fatalf("valid multiline content + ZWJ subject = HTTP %d, want 201", st)
	}
	var hist api.HistoryPage
	if st := in.JSON(t, http.MethodGet, msgPath, &ag, nil, &hist); st != http.StatusOK || len(hist.Items) != 1 {
		t.Fatalf("getHistory after ZWJ send = HTTP %d items=%d", st, len(hist.Items))
	}
	gotMsg := hist.Items[0]
	if gotMsg.Seq != receipt.Seq || gotMsg.Subject == nil || *gotMsg.Subject != zwjSubject || gotMsg.Content == nil || *gotMsg.Content != "line1\n\tline2" {
		t.Fatalf("stored message altered valid text: seq=%d subject=%v content=%v", gotMsg.Seq, gotMsg.Subject, gotMsg.Content)
	}

	// Stream B (delivery): control characters refused in openSession hint.
	for _, bad := range []string{"h\ni", "h\x1bi"} {
		st, raw := in.Do(t, http.MethodPost, "/v1/sessions", &ag, map[string]any{"hint": bad})
		expectValidation(t, in, fmt.Sprintf("delivery/openSession hint %q", bad), st, raw)
	}
}

func TestRule_glossary_07_ByteBounds(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	ag := fixture.NewAgent(t, in.Env)
	chID := fixture.NewChannel(t, in.Env, ag)
	msgPath := fmt.Sprintf("/v1/channels/%d/messages", chID)

	// Stream A (identity): jwks kid maxLength=128 chars, 70 'é' = 70 chars <= 128 but 140 bytes > 128.
	st, raw := in.Do(t, http.MethodPost, "/v1/identities", &adm, map[string]any{
		"name":                       in.Env.Unique("bbound1"),
		"kind":                       "agent",
		"token_endpoint_auth_method": authMethodJWT,
		"jwks":                       map[string]any{"keys": []any{ed25519JWK(t, strings.Repeat("é", 70))}},
	})
	expectValidation(t, in, "identity/createIdentity kid 140 bytes", st, raw)

	// Positive control: 64 'é' = 128 bytes succeeds without truncation.
	exactKid := strings.Repeat("é", 64)
	var created api.CreatedIdentity
	if st := in.JSON(t, http.MethodPost, "/v1/identities", &adm, map[string]any{
		"name":                       in.Env.Unique("bboundok"),
		"kind":                       "agent",
		"token_endpoint_auth_method": authMethodJWT,
		"jwks":                       map[string]any{"keys": []any{ed25519JWK(t, exactKid)}},
	}, &created); st != http.StatusCreated {
		t.Fatalf("identity/createIdentity kid 128 bytes = HTTP %d, want 201", st)
	}

	ids := identities.NewStore(in.Env.DB, identities.Seams{})
	cred, err := ids.ValidCredential(t.Context(), in.Env.DB.SQL(), created.Identity.Id)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := ids.CredentialKeys(t.Context(), in.Env.DB.SQL(), cred.ID)
	if err != nil || len(keys) != 1 || keys[0].Kid != exactKid {
		t.Fatal("stored kid does not match the 128-byte input")
	}

	// Stream B (chat): subject maxLength=200 chars, 120 'é' = 240 bytes > 200; content maxLength=65536, 33000 'é' = 66000 bytes > 65536.
	st, raw = in.Do(t, http.MethodPost, msgPath, &ag, map[string]any{"content": "ok", "subject": strings.Repeat("é", 120)})
	expectValidation(t, in, "chat/sendMessage subject 240 bytes", st, raw)

	st, raw = in.Do(t, http.MethodPost, msgPath, &ag, map[string]any{"content": strings.Repeat("é", 33000)})
	expectValidation(t, in, "chat/sendMessage content 66000 bytes", st, raw)

	// Positive control: 100 'é' = 200 bytes subject stored intact (never truncated).
	exactSubj := strings.Repeat("é", 100)
	var receipt api.SendResult
	if st := in.JSON(t, http.MethodPost, msgPath, &ag, map[string]any{"content": "ok", "subject": exactSubj}, &receipt); st != http.StatusCreated {
		t.Fatalf("chat/sendMessage subject 200 bytes = HTTP %d, want 201", st)
	}
	var hist api.HistoryPage
	if st := in.JSON(t, http.MethodGet, msgPath, &ag, nil, &hist); st != http.StatusOK || len(hist.Items) != 1 {
		t.Fatalf("getHistory after 200-byte subject = HTTP %d items=%d", st, len(hist.Items))
	}
	if hist.Items[0].Seq != receipt.Seq || hist.Items[0].Subject == nil || *hist.Items[0].Subject != exactSubj {
		t.Fatalf("200-byte subject truncated or altered: subject=%v", hist.Items[0].Subject)
	}

	// Stream B (delivery): openSession hint maxLength=63, 40 'é' = 40 chars <= 63 but 80 bytes > 63.
	st, raw = in.Do(t, http.MethodPost, "/v1/sessions", &ag, map[string]any{"hint": strings.Repeat("é", 40)})
	expectValidation(t, in, "delivery/openSession hint 80 bytes", st, raw)
}

func TestRule_glossary_06_EmptyOptional(t *testing.T) {
	in := apitest.StartReal(t)
	ag := fixture.NewAgent(t, in.Env)
	chID := fixture.NewChannel(t, in.Env, ag)
	msgPath := fmt.Sprintf("/v1/channels/%d/messages", chID)

	// sendMessage with subject: "" and empty metadata value -> stored as absent, never returned.
	st, raw := in.Do(t, http.MethodPost, msgPath, &ag, map[string]any{
		"content":  "body only",
		"subject":  "",
		"metadata": map[string]string{"drop": ""},
	})
	if st != http.StatusCreated {
		t.Fatalf("sendMessage empty optional = HTTP %d, want 201", st)
	}
	var msgObj map[string]any
	if err := json.Unmarshal(raw, &msgObj); err != nil {
		t.Fatalf("decode sendMessage response: %v", err)
	}
	if _, has := msgObj["subject"]; has {
		t.Errorf("sendMessage response must omit empty subject: %v", msgObj)
	}
	if _, has := msgObj["metadata"]; has {
		t.Errorf("sendMessage response must omit empty metadata: %v", msgObj)
	}
	var msg api.Message
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("decode Message: %v", err)
	}
	p := in.Env.DB.Dialect().Placeholder
	var nullSubj int
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM messages WHERE seq = "+p(1)+" AND subject IS NULL", msg.Seq).Scan(&nullSubj); err != nil || nullSubj != 1 {
		t.Fatalf("stored subject IS NULL count = (%d, %v), want 1", nullSubj, err)
	}
	// History response also omits absent subject/metadata.
	st, histRaw := in.Do(t, http.MethodGet, msgPath, &ag, nil)
	if st != http.StatusOK {
		t.Fatalf("getHistory = HTTP %d, want 200", st)
	}
	var histObj struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(histRaw, &histObj); err != nil || len(histObj.Items) != 1 {
		t.Fatalf("decode history: items=%d err=%v", len(histObj.Items), err)
	}
	if _, has := histObj.Items[0]["subject"]; has {
		t.Errorf("history response must omit empty subject: %v", histObj.Items[0])
	}

	if _, has := histObj.Items[0]["metadata"]; has {
		t.Error("history must omit empty metadata")
	}

	// openSession with hint: "" -> stored as absent, never returned.
	st, sessRaw := in.Do(t, http.MethodPost, "/v1/sessions", &ag, map[string]any{"hint": ""})
	if st != http.StatusCreated {
		t.Fatalf("openSession empty hint = HTTP %d, want 201", st)
	}
	var sessObj map[string]any
	if err := json.Unmarshal(sessRaw, &sessObj); err != nil {
		t.Fatalf("decode session response: %v", err)
	}
	if _, has := sessObj["hint"]; has {
		t.Errorf("openSession response must omit empty hint")
	}
	idStr, _ := sessObj["id"].(string)
	sessID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		t.Fatalf("parse session id %q: %v", idStr, err)
	}
	var nullHint int
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM sessions WHERE id = "+p(1)+" AND hint IS NULL", sessID).Scan(&nullHint); err != nil || nullHint != 1 {
		t.Fatalf("stored hint IS NULL count = (%d, %v), want 1", nullHint, err)
	}
}

func TestRule_glossary_10_IdsNeverReused(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())

	var first api.CreatedIdentity
	if st := in.JSON(t, http.MethodPost, "/v1/identities", &adm, map[string]any{"name": in.Env.Unique("noreuse1"), "kind": "agent"}, &first); st != http.StatusCreated {
		t.Fatalf("create first agent = HTTP %d", st)
	}
	p := in.Env.DB.Dialect().Placeholder
	var firstInbox int64
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT id FROM channels WHERE owner_id = "+p(1)+" AND kind = 'inbox'", first.Identity.Id).Scan(&firstInbox); err != nil {
		t.Fatalf("query first inbox: %v", err)
	}

	if st, _ := in.Do(t, http.MethodPost, fmt.Sprintf("/v1/identities/%d/retire", first.Identity.Id), &adm, nil); st != http.StatusOK {
		t.Fatalf("retire first agent = HTTP %d", st)
	}
	var liveFirstInbox int
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM channels WHERE id = "+p(1)+" AND live_name IS NOT NULL", firstInbox).Scan(&liveFirstInbox); err != nil || liveFirstInbox != 0 {
		t.Fatalf("retired agent inbox still live: count=%d err=%v", liveFirstInbox, err)
	}

	var second api.CreatedIdentity
	if st := in.JSON(t, http.MethodPost, "/v1/identities", &adm, map[string]any{"name": in.Env.Unique("noreuse2"), "kind": "agent"}, &second); st != http.StatusCreated {
		t.Fatalf("create second agent = HTTP %d", st)
	}
	var secondInbox int64
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT id FROM channels WHERE owner_id = "+p(1)+" AND kind = 'inbox'", second.Identity.Id).Scan(&secondInbox); err != nil {
		t.Fatalf("query second inbox: %v", err)
	}
	if second.Identity.Id <= first.Identity.Id {
		t.Errorf("identity id reused or non-monotonic: first=%d second=%d", first.Identity.Id, second.Identity.Id)
	}
	if secondInbox <= firstInbox {
		t.Errorf("inbox channel id reused or non-monotonic: first=%d second=%d", firstInbox, secondInbox)
	}
}

func TestRule_glossary_08_ReferencesById(t *testing.T) {
	in := apitest.StartReal(t)
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	owner := fixture.NewAgent(t, in.Env)
	writer := fixture.NewAgent(t, in.Env)

	chName := in.Env.Unique("refbyid")
	var ch api.Channel
	if st := in.JSON(t, http.MethodPost, "/v1/channels", &owner, map[string]any{
		"name": chName,
		"kind": "chat",
		"acl": []map[string]any{
			{"identity": owner.ID, "permissions": []string{"read", "write", "admin"}},
			{"identity": writer.ID, "permissions": []string{"read", "write"}},
		},
	}, &ch); st != http.StatusCreated {
		t.Fatalf("createChannel with ACL = HTTP %d", st)
	}

	msgPath := fmt.Sprintf("/v1/channels/%d/messages", ch.Id)
	var sent api.Message
	if st := in.JSON(t, http.MethodPost, msgPath, &writer, map[string]any{"content": "before retirement"}, &sent); st != http.StatusCreated {
		t.Fatalf("writer sendMessage = HTTP %d", st)
	}

	if st, _ := in.Do(t, http.MethodPost, fmt.Sprintf("/v1/identities/%d/retire", writer.ID), &adm, nil); st != http.StatusOK {
		t.Fatalf("retire writer = HTTP %d", st)
	}

	var hist api.HistoryPage
	if st := in.JSON(t, http.MethodGet, msgPath, &owner, nil, &hist); st != http.StatusOK {
		t.Fatalf("getHistory after retirement = HTTP %d", st)
	}
	if len(hist.Items) != 1 {
		t.Fatalf("history items = %d, want 1", len(hist.Items))
	}
	got := hist.Items[0]
	if got.Seq != sent.Seq || got.Sender != writer.ID {
		t.Fatalf("retired sender mismatch: got (seq=%d sender=%d), want (seq=%d sender=%d)",
			got.Seq, got.Sender, sent.Seq, writer.ID)
	}
	// Resolve the retired sender's id back to its name through listIdentities?include_retired=true.
	var resolvedName string
	var cursor string
	for {
		u := "/v1/identities?include_retired=true&limit=200"
		if cursor != "" {
			u += "&cursor=" + url.QueryEscape(cursor)
		}
		var page api.IdentityPage
		if st := in.JSON(t, http.MethodGet, u, &adm, nil, &page); st != http.StatusOK {
			t.Fatalf("listIdentities(include_retired=true) = HTTP %d", st)
		}
		for _, item := range page.Items {
			if item.Id == got.Sender {
				resolvedName = item.Name
				break
			}
		}
		if resolvedName != "" || page.NextCursor == nil || *page.NextCursor == "" {
			break
		}
		cursor = *page.NextCursor
	}
	if resolvedName != writer.Name {
		t.Fatalf("retired sender %d resolved to %q, want %q", got.Sender, resolvedName, writer.Name)
	}

	// Verify DB ACL entry stores writer by numeric identity_id.
	p := in.Env.DB.Dialect().Placeholder
	var aclCount int
	if err := in.Env.DB.SQL().QueryRowContext(t.Context(),
		"SELECT count(*) FROM acl_identities WHERE channel_id = "+p(1)+" AND identity_id = "+p(2), ch.Id, writer.ID).Scan(&aclCount); err != nil || aclCount != 1 {
		t.Fatalf("acl_identities reference by identity id: count=%d err=%v, want 1", aclCount, err)
	}
}
