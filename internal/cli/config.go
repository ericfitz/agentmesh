package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/ericfitz/agentmesh/internal/atomicfile"
	"github.com/ericfitz/agentmesh/internal/credential"
	"github.com/ericfitz/agentmesh/internal/profile"
	"github.com/ericfitz/agentmesh/internal/repoconfig"
)

// ConfigOptions configures Config. Zero values mean "detect".
type ConfigOptions struct {
	// Profile and Identity are -profile and -identity.
	Profile, Identity string
	Remove, DryRun    bool
	Home              string   // home directory; "": os.UserHomeDir
	Cwd               string   // working directory; "": os.Getwd
	Environ           []string // nil: os.Environ
}

// Config configures the repository containing Cwd: it selects or creates the
// repository's profile, writes .local/agentmesh.json and git-ignores .local/.
// It guards harness configuration only, so it has no Windows PATH check.
func Config(o ConfigOptions, out io.Writer) error {
	if o.Home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		o.Home = h
	}
	if o.Cwd == "" {
		c, err := os.Getwd()
		if err != nil {
			return err
		}
		o.Cwd = c
	}
	if o.Environ == nil {
		o.Environ = os.Environ()
	}
	if o.Remove && (o.Profile != "" || o.Identity != "") {
		return &usageError{"-remove acts on the profile the repository selects; it takes neither -profile nor -identity"}
	}
	root := gitRoot(o.Cwd)
	if root == "" {
		return &usageError{"not inside a git repository; to configure the harnesses run `agentmesh install`"}
	}
	// The repository step uses none of the LookPath, Run, OS or Executable seams.
	in := &installer{InstallOptions: InstallOptions{DryRun: o.DryRun, Home: o.Home, Environ: o.Environ}, out: out, profile: o.Profile, identity: o.Identity}
	if o.Remove {
		return in.unconfigure(root)
	}
	return in.repo(root)
}

// RunConfig is `agentmesh config [-profile P] [-identity I] [-dry-run]` or
// `agentmesh config -remove [-dry-run]`.
func RunConfig(ctx context.Context, args []string, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	_, _ = ctx, stdin
	fs := newFlagSet("config", stderr)
	var o ConfigOptions
	fs.BoolVar(&o.DryRun, "dry-run", false, "print the actions and write nothing")
	fs.BoolVar(&o.Remove, "remove", false, "undo config: remove .local/agentmesh.json and the repository's own profile (the one named like the repository; another profile is kept)")
	fs.StringVar(&o.Profile, "profile", "", "profile for this repository (default: the repository name)")
	fs.StringVar(&o.Identity, "identity", "", "identity of the repository's new profile (default: the repository name, <user>-home for the home directory)")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "agentmesh config: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	o.Environ = environ
	if h, ok := profile.Getenv(environ, "HOME"); ok {
		o.Home = h
	}
	if err := Config(o, stdout); err != nil {
		var ue *usageError
		if errors.As(err, &ue) {
			_, _ = fmt.Fprintf(stderr, "agentmesh config: %v\n", err)
			return 2
		}
		return fail(stderr, err)
	}
	return 0
}

// usageError marks a failure the operator fixes with a flag or a different
// directory.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

// repo is the repository step (Decision (Eric, 2026-10-21), item 5): select
// or create the repository's profile, write .local/agentmesh.json, git-ignore
// .local/ and print the next step.
func (in *installer) repo(root string) error {
	if !in.mcpConfigured() {
		in.say("warning: no agentmesh MCP entry found in ~/.claude.json, ~/.codex/config.toml, or ~/.grok/config.toml; run `agentmesh install` first")
	}
	base := filepath.Base(root)
	name := in.profile
	existing, err := repoconfig.Find(root)
	if err != nil {
		return err
	}
	switch {
	case name != "":
	case existing != nil:
		name = existing.Profile
	default:
		name = base
	}
	if err := repoconfig.ValidProfileName(name); err != nil {
		return &usageError{fmt.Sprintf("profile name %q is not usable (%v); pass -profile", name, err)}
	}
	cfgDir, err := profile.ConfigDir(in.Environ)
	if err != nil {
		return err
	}
	cfg, err := profile.Load(filepath.Join(cfgDir, "config.json"))
	if err != nil {
		return err
	}
	p, defined := cfg.Profiles[name]
	if !defined {
		id := in.identity
		if id == "" {
			id = base
			if h, ok := homeDerivedIdentity(root, func() (string, error) { return in.Home, nil }, osUserName); ok {
				id = h
			}
			if err := validIdentity(id); err != nil {
				return &usageError{fmt.Sprintf("repository name %q is not a valid identity (%v); pass -identity", id, err)}
			}
		} else if err := validIdentity(id); err != nil {
			return &usageError{fmt.Sprintf("-identity %q: %v", id, err)}
		}
		p = profile.Profile{Name: name, Mode: profile.ModeLocal, Identity: id}
		if d, ok := cfg.Profiles["default"]; ok && d.Mode == profile.ModeServer {
			p.Mode, p.Server = d.Mode, d.Server
		}
		if err := in.addProfile(cfg, p); err != nil {
			return err
		}
	} else {
		in.say("  profile %s already defined in %s; left unchanged", name, cfg.Path)
		if in.identity != "" {
			in.say("  -identity %s ignored: profile %s keeps its identity %q; edit it in %s", in.identity, name, p.Identity, cfg.Path)
		}
	}
	if err := in.repoFile(root, existing, name); err != nil {
		return err
	}
	if err := in.gitignore(filepath.Join(root, ".gitignore")); err != nil {
		return err
	}
	in.nextStep(cfgDir, p)
	return nil
}

// unconfigure undoes repo: it removes the selected profile from config.json
// (after a config.json.bak copy) when its name is the repository's default
// profile name (the repository directory's base name, what config creates
// without -profile; Eric, 2026-11-22), never `default`, never an undefined
// name, never a profile of another name (kept, with a note); and it deletes
// <root>/.local/agentmesh.json. The .gitignore line and the profile's
// credentials stay. A second run finds no file and changes nothing.
func (in *installer) unconfigure(root string) error {
	existing, err := repoconfig.Find(root)
	if err != nil {
		return err
	}
	if existing == nil {
		in.say("nothing to remove: %s not present", filepath.Join(root, filepath.FromSlash(repoconfig.FileName)))
		return nil
	}
	name := existing.Profile
	cfgDir, err := profile.ConfigDir(in.Environ)
	if err != nil {
		return err
	}
	cfg, err := profile.Load(filepath.Join(cfgDir, "config.json"))
	if err != nil {
		return err
	}
	_, defined := cfg.Profiles[name]
	base := filepath.Base(root)
	switch {
	case name == "default":
		in.say("  profile default is kept in %s", cfg.Path)
	case !defined:
		in.say("  profile %s is not defined in %s; nothing to remove there", name, cfg.Path)
	case name != base:
		// config creates only the profile named like the repository; any other
		// was chosen with -profile and may be shared with other repositories.
		in.say("  profile %s is kept in %s: it is not named like this repository (%s), so config did not create it and other repositories may use it", name, cfg.Path, base)
	case in.DryRun:
		in.say("  other repositories that select profile %s will no longer resolve it (restore from %s.bak)", name, cfg.Path)
		in.say("would remove profile %s from %s (backup at %s.bak)", name, cfg.Path, cfg.Path)
	default:
		in.say("  other repositories that select profile %s will no longer resolve it (restore from %s.bak)", name, cfg.Path)
		if old, err := atomicfile.Read(cfg.Path); err == nil {
			if err := os.WriteFile(cfg.Path+".bak", old, 0o600); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		delete(cfg.Profiles, name)
		if err := cfg.Save(); err != nil {
			return err
		}
		in.say("removed profile %s from %s (backup at %s.bak)", name, cfg.Path, cfg.Path)
	}
	if in.DryRun {
		in.say("would remove %s", existing.Path)
	} else {
		if err := os.Remove(existing.Path); err != nil && !os.IsNotExist(err) {
			return err
		}
		in.say("removed %s", existing.Path)
	}
	in.say("  the .local/ line in %s stays", filepath.Join(root, ".gitignore"))
	if name != "default" {
		if dir := profile.CredentialDir(cfgDir, name); dirExists(dir) {
			in.say("  credentials in %s stay until `agentmesh uninstall -purge`", dir)
		}
	}
	return nil
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// homeDerivedIdentity is Decision 15: a repository rooted at the home
// directory (both resolved through symlinks) is named <user>-home, so a name
// derived from the directory never equals the human's login name. ok is false
// when dir is not the home directory or the login name is unknown.
func homeDerivedIdentity(dir string, home func() (string, error), user func() string) (string, bool) {
	u := user()
	if u == "" {
		return "", false
	}
	h, err := home()
	if err != nil || h == "" {
		return "", false
	}
	rd, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false
	}
	rh, err := filepath.EvalSymlinks(h)
	if err != nil || rd != rh {
		return "", false
	}
	return u + "-home", true
}

// addProfile adds p to config.json, copying the file to config.json.bak first
// when it exists.
func (in *installer) addProfile(cfg profile.Config, p profile.Profile) error {
	if in.DryRun {
		in.say("would add profile %s (mode %s, identity %s) to %s", p.Name, p.Mode, p.Identity, cfg.Path)
		return nil
	}
	if old, err := atomicfile.Read(cfg.Path); err == nil {
		if err := os.WriteFile(cfg.Path+".bak", old, 0o600); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	cfg.Profiles[p.Name] = p
	if err := cfg.Save(); err != nil {
		return err
	}
	in.say("added profile %s (mode %s, identity %s) to %s", p.Name, p.Mode, p.Identity, cfg.Path)
	return nil
}

// repoFile writes <root>/.local/agentmesh.json unless it already selects name.
func (in *installer) repoFile(root string, existing *repoconfig.File, name string) error {
	path := filepath.Join(root, filepath.FromSlash(repoconfig.FileName))
	if existing != nil && existing.Profile == name {
		in.say("  %s already selects %s", path, name)
		return nil
	}
	if in.DryRun {
		in.say("would write %s selecting profile %s", path, name)
		return nil
	}
	if _, err := repoconfig.Write(root, name); err != nil {
		return err
	}
	in.say("wrote %s selecting profile %s", path, name)
	return nil
}

// nextStep prints what the operator does next.
func (in *installer) nextStep(cfgDir string, p profile.Profile) {
	if p.Mode == profile.ModeServer {
		cs := credential.Store{Dir: profile.CredentialDir(cfgDir, p.Name)}
		if !cs.Exists(p.Identity) {
			in.say("next: run `agentmesh register` to create your credential on %s", p.Server)
			return
		}
	}
	in.say("next: restart the harness and call the register tool")
}

func (in *installer) gitignore(path string) error {
	body, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, l := range strings.Split(string(body), "\n") {
		switch strings.TrimSpace(l) {
		case ".local", ".local/", "/.local", "/.local/":
			return nil
		}
	}
	s := string(body)
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	return in.write(path, []byte(s+".local/\n"))
}

// gitRoot returns the nearest ancestor of dir (inclusive) containing .git, or
// "" when dir is not inside a repository.
func gitRoot(dir string) string {
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// validIdentity applies the identity name rule through the profile package, so
// package cli does not import the store (the Task 5 import rule).
func validIdentity(id string) error {
	if id == "" {
		return errors.New("must not be empty")
	}
	err := profile.Profile{Mode: profile.ModeLocal, Identity: id}.Validate()
	if err == nil {
		return nil
	}
	return errors.Unwrap(err)
}
