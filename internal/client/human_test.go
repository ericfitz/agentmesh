package client

import (
	"errors"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/profile"
	"github.com/ericfitz/agentmesh/internal/testkit"
)

func TestResolveHumanSignInNeedsOIDC(t *testing.T) {
	e := testkit.NewProfileEnv(t)
	oidc := &profile.OIDC{Issuer: "https://idp.example", ClientID: "cid", RedirectPort: 8765, Scopes: []string{"openid"}}
	e.Save(t,
		profile.Profile{Name: "default", Mode: profile.ModeLocal},
		profile.Profile{Name: "plain", Mode: profile.ModeServer, Server: "http://127.0.0.1:1"},
		profile.Profile{Name: "corp", Mode: profile.ModeServer, Server: "http://127.0.0.1:1", Identity: "profid", OIDC: oidc},
	)
	saveCredential(t, e, "corp", "pat") // agent keys in the same profile never select the identity
	for _, name := range []string{"plain", "default"} {
		_, err := Resolve(Options{Environ: e.Environ, Cwd: t.TempDir(), Profile: name, HumanSignIn: true})
		var re *ResolveError
		if !errors.As(err, &re) || !strings.Contains(err.Error(), "no oidc setting") || !strings.Contains(err.Error(), `"`+name+`"`) {
			t.Errorf("profile %s: err %v, want a ResolveError naming the oidc setting", name, err)
		}
	}
	// AGENTMESH_IDENTITY, the profile's identity and its credentials never select the human's identity.
	env := append(append([]string{}, e.Environ...), "AGENTMESH_IDENTITY=x")
	r, err := Resolve(Options{Environ: env, Cwd: t.TempDir(), Profile: "corp", HumanSignIn: true, FallbackIdentity: "efitz"})
	if err != nil || r.Identity != "" || r.IdentitySource != "sign-in" || r.Profile.OIDC == nil {
		t.Fatalf("Resolve with oidc = %+v, %v", r, err)
	}
	// Without HumanSignIn the same profile still selects the agent's credential.
	if r, err = Resolve(Options{Environ: e.Environ, Cwd: t.TempDir(), Profile: "corp"}); err != nil || r.Identity != "profid" {
		t.Fatalf("agent resolve = %q, %v", r.Identity, err)
	}
}
