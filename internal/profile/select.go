package profile

import (
	"errors"
	"fmt"
	"slices"

	"github.com/ericfitz/agentmesh/internal/names"
	"github.com/ericfitz/agentmesh/internal/repoconfig"
)

// ErrIdentityRequired is wrapped by ResolveIdentity's final error: no source
// named an identity.
var ErrIdentityRequired = errors.New("identity is required")

// Selection holds the inputs of the profile selection order (Decision 21).
type Selection struct {
	Flag string // -profile
	Env  string // the AGENTMESH_PROFILE value
	Cwd  string // where the nearest .local/agentmesh.json search starts
}

// Where a selected profile name came from.
const (
	SourceFlag    = "flag"
	SourceEnv     = "env"
	SourceRepo    = "repo"
	SourceDefault = "default"
)

// SelectName picks the profile name: the flag, then the environment, then the
// nearest repo file, then "default". The repo file is read only when the
// first two are unset; a malformed or non-profile-only file is an error and
// is never skipped.
func SelectName(sel Selection) (name, source string, err error) {
	if sel.Flag != "" {
		return sel.Flag, SourceFlag, nil
	}
	if sel.Env != "" {
		return sel.Env, SourceEnv, nil
	}
	if sel.Cwd != "" {
		f, err := repoconfig.Find(sel.Cwd)
		if err != nil {
			return "", "", err
		}
		if f != nil {
			return f.Profile, SourceRepo, nil
		}
	}
	return "default", SourceDefault, nil
}

// IdentitySelection holds the inputs of the identity selection order
// (Decision 71). Credentials names the files under credentials/<profile>/.
type IdentitySelection struct {
	Flag, Env   string
	Credentials []string
	// Fallback is the last resort, tried only when non-empty (the TUI sets it
	// to the OS login name; every other command leaves it empty).
	Fallback string
	// SkipProfile ignores the profile's own identity and its single
	// credential (the TUI, when the repository file selected the profile).
	SkipProfile bool
}

// ResolveIdentity picks the identity: the flag, the environment, the
// profile's identity, then, in server mode only, the one credential file when
// exactly one exists, then Fallback when set (in server mode only when it is
// one of the credential files). The source is "flag", "env",
// "profile", "credential" or "os-user".
func (p Profile) ResolveIdentity(sel IdentitySelection) (identity, source string, err error) {
	pick := func(id, src string) (string, string, error) {
		if err := names.FileNameRule(id); err != nil {
			return "", "", fmt.Errorf("identity %q (%s): %w", id, src, err)
		}
		return id, src, nil
	}
	switch {
	case sel.Flag != "":
		return pick(sel.Flag, "flag")
	case sel.Env != "":
		return pick(sel.Env, "env")
	case p.Identity != "" && !sel.SkipProfile:
		return pick(p.Identity, "profile")
	case p.Mode == ModeServer && len(sel.Credentials) == 1 && !sel.SkipProfile:
		return pick(sel.Credentials[0], "credential")
	case sel.Fallback != "" && p.Mode != ModeServer:
		return pick(sel.Fallback, "os-user")
	case sel.Fallback != "" && slices.Contains(sel.Credentials, sel.Fallback):
		return pick(sel.Fallback, "os-user")
	}
	return "", "", fmt.Errorf("%w: pass -identity, set AGENTMESH_IDENTITY, or set identity in profile %q", ErrIdentityRequired, p.Name)
}
