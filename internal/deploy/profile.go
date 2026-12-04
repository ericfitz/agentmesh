package deploy

import (
	"fmt"
	"path/filepath"
	"reflect"

	"github.com/ericfitz/agentmesh/internal/profile"
)

// Human sign-in values of the deployment's Dex (plan names table).
const (
	dexRedirectPort = 8765
	profileName     = "default"
)

// wantProfile is the default profile this deployment needs (ruling 7).
func wantProfile(o options, thumbprint, installation string) profile.Profile {
	p := profile.Profile{
		Name:           profileName,
		Mode:           profile.ModeServer,
		Server:         o.url(),
		RootThumbprint: thumbprint,
		Installation:   installation,
		InsecureHTTP:   o.insecureHTTP(),
	}
	if o.Human != "" {
		p.OIDC = &profile.OIDC{
			Issuer:       dexIssuer(o.DexPort),
			ClientID:     dexClientID,
			RedirectPort: dexRedirectPort,
			Scopes:       []string{"openid", "email", "offline_access"},
		}
	}
	return p
}

// reconcileProfile compares the "default" entry of <configDir>/config.json with
// want and writes at most what ruling 8 allows: the whole profile when there is
// none, else only its oidc block, and only for a profile that already points at
// this deployment's server (and the same root, if it pins one). line goes to standard output and notice to
// standard error when not empty.
//
// Second run: the entry matches, so nothing is written. A config.json that does
// not load is an error and stays as it is.
func reconcileProfile(configDir string, want profile.Profile) (line, notice string, err error) {
	file := filepath.Join(configDir, "config.json")
	cfg, err := profile.Load(file)
	if err != nil {
		return "", "", err
	}
	cur, ok := cfg.Profiles[profileName]
	if !ok {
		cfg.Profiles[profileName] = want
		if err := cfg.Save(); err != nil {
			return "", "", err
		}
		return fmt.Sprintf("profile default: written to %s", file), "", nil
	}
	if cur.Mode != profile.ModeServer || cur.Server != want.Server {
		who := "a local-mode profile"
		if cur.Mode == profile.ModeServer {
			who = "a profile for " + profile.RedactURL(cur.Server)
		}
		return "", fmt.Sprintf("%s: profile %q in %s is %s; it was not changed. To use this deployment, register under another profile: agentmesh register -profile NAME -server %s -root-thumbprint %s -installation %s",
			Program, profileName, file, who, want.Server, want.RootThumbprint, want.Installation), nil
	}
	// An entry that pins no root has nothing to conflict: the client pins on
	// first contact, and ruling 8 lets up change nothing but oidc.
	if cur.RootThumbprint != "" && cur.RootThumbprint != want.RootThumbprint {
		old := cur.RootThumbprint
		return "", fmt.Sprintf("%s: profile %q in %s pins root %s for %s, and this deployment's root is %s; the profile was not changed. To use the new root: set \"root_thumbprint\" to %s in %s, then run agentmesh register -accept-new-root for each identity (the old database held its key; agentmesh login -accept-new-root does the same for an identity the new database already holds).",
			Program, profileName, file, old, want.Server, want.RootThumbprint, want.RootThumbprint, file), nil
	}
	if want.OIDC == nil || (cur.OIDC != nil && reflect.DeepEqual(*cur.OIDC, *want.OIDC)) {
		return "", "", nil
	}
	cur.OIDC = want.OIDC
	cfg.Profiles[profileName] = cur
	if err := cfg.Save(); err != nil {
		return "", "", err
	}
	return fmt.Sprintf("profile default: oidc set to %s in %s", want.OIDC.Issuer, file), "", nil
}
