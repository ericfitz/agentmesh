package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/testkit"

	"github.com/ericfitz/agentmesh/internal/profile"
)

func TestLoginHumanNoOIDC(t *testing.T) {
	e := newTestEnv(t)
	e.writeProfile(t, profile.Profile{Name: "lab", Mode: profile.ModeServer, Server: "http://127.0.0.1:1"})
	var out, errb testkit.LockedBuffer
	code := RunLogin(context.Background(), []string{"-profile", "lab", "-human"}, e.Environ, nil, &out, &errb)
	if code != 2 || !strings.Contains(errb.String(), "oidc") || out.String() != "" {
		t.Fatalf("exit %d stdout %q stderr %q", code, out.String(), errb.String())
	}
}

func TestLoginHumanIdentityRefused(t *testing.T) {
	e := newTestEnv(t)
	e.writeProfile(t, profile.Profile{Name: "lab", Mode: profile.ModeServer, Server: "http://127.0.0.1:1",
		OIDC: &profile.OIDC{Issuer: "https://idp.example", ClientID: "cid", RedirectPort: 8765, Scopes: []string{"openid"}}})
	var out, errb testkit.LockedBuffer
	code := RunLogin(context.Background(), []string{"-profile", "lab", "-human", "-identity", "sam"}, e.Environ, nil, &out, &errb)
	if code != 2 || !strings.Contains(errb.String(), "-identity does not apply") {
		t.Fatalf("exit %d stderr %q", code, errb.String())
	}
	// A local profile is refused by the existing mode check.
	errb = testkit.LockedBuffer{}
	if code := RunLogin(context.Background(), []string{"-human"}, e.Environ, nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), "server profiles only") {
		t.Fatalf("local: exit %d stderr %q", code, errb.String())
	}
}
