package opmeta

import (
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/ericfitz/agentmesh/internal/api"
)

func loadSpec(t *testing.T) *openapi3.T {
	t.Helper()
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestOpmeta_Load(t *testing.T) {
	tab, err := Load(loadSpec(t))
	if err != nil {
		t.Fatal(err)
	}
	ops := tab.All()
	if len(ops) != 71 {
		t.Fatalf("%d operations, want 71", len(ops))
	}
	counts := map[Bearer]int{}
	for _, op := range ops {
		counts[op.Bearer]++
		if op.Spec == nil || op.Name != SnakeName(op.ID) {
			t.Errorf("%s: Spec %v, Name %q", op.ID, op.Spec, op.Name)
		}
		if got, ok := tab.ByID(op.ID); !ok || got != op {
			t.Errorf("ByID(%s) does not return the operation", op.ID)
		}
	}
	if counts[BearerRequired] != 63 || counts[BearerOptional] != 1 || counts[BearerNone] != 7 {
		t.Errorf("bearer counts %v, want 63 required, 1 optional, 7 none", counts)
	}
	if h, _ := tab.ByID("getHealth"); h.Bearer != BearerOptional {
		t.Errorf("getHealth bearer %v, want optional", h.Bearer)
	}
	if l, _ := tab.ByID("getLiveness"); l.Bearer != BearerNone || !l.RateExempt || l.Method != "GET" || l.Path != "/livez" {
		t.Errorf("getLiveness = %+v", l)
	}
	for _, list := range [][]string{authEndpointIDs, oauthIDs, contentWriteIDs, rateExemptIDs} {
		for _, id := range list {
			if _, ok := tab.ByID(id); !ok {
				t.Errorf("flag list names %s, which is no operation", id)
			}
		}
	}
	flags := func(f func(*Op) bool) []string {
		var out []string
		for _, op := range ops {
			if f(op) {
				out = append(out, op.ID)
			}
		}
		slices.Sort(out)
		return out
	}
	check := func(name string, got, want []string) {
		want = slices.Sorted(slices.Values(want))
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	check("AuthEndpoint", flags(func(o *Op) bool { return o.AuthEndpoint }), []string{"registerClient", "updateClient", "issueToken", "revokeToken"})
	check("OAuth", flags(func(o *Op) bool { return o.OAuth }), []string{"registerClient", "updateClient", "issueToken", "revokeToken", "getAuthorizationServerMetadata"})
	check("ContentWrite", flags(func(o *Op) bool { return o.ContentWrite }), []string{"sendMessage", "createMemory", "editMemory", "createTask", "updateTask"})
	check("RateExempt", flags(func(o *Op) bool { return o.RateExempt }), []string{"getLiveness", "getHealth"})
	if mp := flags(func(o *Op) bool { return o.MergePatch }); len(mp) == 0 {
		t.Error("no merge-patch operation found")
	}
	if _, ok := tab.ByID("nope"); ok {
		t.Error("ByID(nope) found an operation")
	}
	if SnakeName("getHistory") != "get_history" || SnakeName("issueToken") != "issue_token" ||
		SnakeName("peek") != "peek" || SnakeName("getAuthorizationServerMetadata") != "get_authorization_server_metadata" {
		t.Error("SnakeName is wrong")
	}
}

func TestOpmeta_UnknownSecurity(t *testing.T) {
	doc := loadSpec(t)
	var declared []string
	for name := range doc.Components.SecuritySchemes {
		declared = append(declared, name)
	}
	slices.Sort(declared)
	if want := slices.Sorted(slices.Values(knownSchemes)); !slices.Equal(declared, want) {
		t.Fatalf("components.securitySchemes %v, table knows %v", declared, want)
	}
	op := doc.Paths.Find("/v1/info").Get
	op.Security = openapi3.NewSecurityRequirements().With(openapi3.SecurityRequirement{"mysteryAuth": {}})
	_, err := Load(doc)
	if err == nil || !strings.Contains(err.Error(), "getInfo") || !strings.Contains(err.Error(), "mysteryAuth") {
		t.Fatalf("Load = %v, want an error naming getInfo and mysteryAuth", err)
	}
}

func TestOpmeta_UnknownOperation(t *testing.T) {
	doc := loadSpec(t)
	doc.Paths.Set("/v1/extra", &openapi3.PathItem{Get: &openapi3.Operation{OperationID: "GetExtra"}})
	if _, err := Load(doc); err == nil || !strings.Contains(err.Error(), "GET /v1/extra") {
		t.Fatalf("Load = %v, want an error naming GET /v1/extra", err)
	}
}

// TestOpmeta_BearerNames pins which operations take no bearer or an optional one.
func TestOpmeta_BearerNames(t *testing.T) {
	tab, err := Load(loadSpec(t))
	if err != nil {
		t.Fatal(err)
	}
	var none, optional []string
	for _, op := range tab.All() {
		switch op.Bearer {
		case BearerNone:
			none = append(none, op.ID)
		case BearerOptional:
			optional = append(optional, op.ID)
		}
	}
	wantNone := []string{"getAuthorizationServerMetadata", "getInfo", "getLiveness", "issueToken", "registerClient", "revokeToken", "updateClient"}
	if !slices.Equal(none, wantNone) || !slices.Equal(optional, []string{"getHealth"}) {
		t.Errorf("none %v, optional %v", none, optional)
	}
}

// TestOpmeta_MissingSecurity: an operation with no security declaration and
// no top-level one to inherit fails Load, naming it.
func TestOpmeta_MissingSecurity(t *testing.T) {
	doc := loadSpec(t)
	doc.Security = nil
	if _, err := Load(doc); err == nil || !strings.Contains(err.Error(), "security") {
		t.Fatalf("Load = %v, want an error naming a missing security declaration", err)
	}
}

// TestOpmeta_OAuthBodyOperationsAreAuthEndpoints: every operation under
// /oauth/ that takes a request body has AuthEndpoint set, so it gets the
// 64 KiB body bound (api-20) and the auth rate limit (api-32), and the four
// known endpoints are among them.
func TestOpmeta_OAuthBodyOperationsAreAuthEndpoints(t *testing.T) {
	tab, err := Load(loadSpec(t))
	if err != nil {
		t.Fatal(err)
	}
	var withBody []string
	for _, op := range tab.All() {
		if !strings.HasPrefix(op.Path, "/oauth/") || op.Spec.RequestBody == nil {
			continue
		}
		withBody = append(withBody, op.ID)
		if !op.AuthEndpoint {
			t.Errorf("%s %s takes a body and lacks AuthEndpoint", op.Method, op.Path)
		}
	}
	slices.Sort(withBody)
	if want := []string{"issueToken", "registerClient", "revokeToken", "updateClient"}; !slices.Equal(withBody, want) {
		t.Errorf("OAuth operations with a body = %v, want %v", withBody, want)
	}
}
