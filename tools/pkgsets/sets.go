package main

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

const module = "github.com/ericfitz/agentmesh"

// lister runs `go list` with GOOS=goos and CGO_ENABLED=0 and returns its standard output.
type lister func(goos string, args ...string) ([]byte, error)

// clients are the packages whose binaries run on the user's machine (m11 FULL and INTERIM clauses together).
var clients = []string{".", "./cmd/agentmesh-mcponly"} // Task 13 adds ./cmd/agentmesh-deploy

const serverBinary = "./cmd/agentmesh-server"
const serverTags = "awskms,gcpkms,azurekms,hashivault"

// nativeDespite lists a package that counts as native although its tests link the named server-only packages.
// A stale entry (the package no longer links them, or they are no longer server-only) fails check.
var nativeDespite = map[string][]string{
	// Two constants of the Slack port in the bounds table. The package ships in the client through local mode
	// until plan 3, which makes it server-only and deletes this entry.
	"internal/server": {"internal/slackapi"},
}

// inModule reports whether an import path belongs to this module.
func inModule(p string) bool { return p == module || strings.HasPrefix(p, module+"/") }

// rel makes a module import path relative ("." for the root).
func rel(p string) string { return strings.TrimPrefix(strings.TrimPrefix(p, module), "/") }

// stripVariant drops the " [x.test]" suffix of a recompiled package.
func stripVariant(p string) string {
	if i := strings.Index(p, " ["); i >= 0 {
		return p[:i]
	}
	return p
}

func listModule(ls lister, goos string, args ...string) (map[string]bool, error) {
	out, err := ls(goos, args...)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, l := range strings.Split(string(out), "\n") {
		if p := stripVariant(strings.TrimSpace(l)); inModule(p) {
			set[p] = true
		}
	}
	return set, nil
}

func sortedKeys(m map[string]bool) []string {
	s := make([]string, 0, len(m))
	for k := range m {
		s = append(s, k)
	}
	sort.Strings(s)
	return s
}

func clientDeps(ls lister, goos string) (map[string]bool, error) {
	args := append([]string{"list", "-deps", "-f", "{{.ImportPath}}"}, clients...)
	return listModule(ls, goos, args...)
}

// serverOnly: the module's packages in `go list -deps -tags serverTags serverBinary` and in no client's `go list -deps`, all for linux.
func serverOnly(ls lister) ([]string, error) {
	srv, err := listModule(ls, "linux", "list", "-deps", "-tags", serverTags, "-f", "{{.ImportPath}}", serverBinary)
	if err != nil {
		return nil, err
	}
	cl, err := clientDeps(ls, "linux")
	if err != nil {
		return nil, err
	}
	only := map[string]bool{}
	for p := range srv {
		if !cl[p] {
			only[p] = true
		}
	}
	if len(only) == 0 {
		return nil, fmt.Errorf("pkgsets: no server-only package: the selection is broken")
	}
	return sortedKeys(only), nil
}

// linkSets: for every package of `./...` under goos, the module packages its test binary links (`go list -deps -test`),
// itself included; a package without tests links its own dependencies.
func linkSets(ls lister, goos string) (map[string][]string, error) {
	out, err := ls(goos, "list", "-test", "-f", "{{.ImportPath}}\t{{join .Deps \";\"}}", "./...")
	if err != nil {
		return nil, err
	}
	raw := map[string][]string{}         // path -> its recompiled variants ("q [p.test]")
	deps := map[string]map[string]bool{} // import path as listed -> module packages it links
	for _, l := range strings.Split(string(out), "\n") {
		l = strings.TrimRight(l, "\r")
		if strings.TrimSpace(l) == "" {
			continue
		}
		path, rest, _ := strings.Cut(l, "\t")
		set := map[string]bool{}
		for _, d := range strings.Split(rest, ";") {
			d = strings.TrimSpace(d)
			if v := stripVariant(d); inModule(v) {
				set[v] = true
			}
			if d != stripVariant(d) {
				raw[path] = append(raw[path], d)
			}
		}
		deps[path] = set
	}
	res := map[string][]string{}
	for path, set := range deps {
		if strings.Contains(path, " [") || strings.HasSuffix(path, ".test") || !inModule(path) {
			continue
		}
		all := map[string]bool{path: true}
		for d := range set {
			all[d] = true
		}
		for d := range deps[path+".test"] {
			all[d] = true
		}
		// The external test package ("p_test [p.test]") and other variants carry their own dependencies.
		for _, v := range raw[path+".test"] {
			for d := range deps[v] {
				all[d] = true
			}
		}
		res[path] = sortedKeys(all)
	}
	return res, nil
}

// linked returns the server-only packages a package's link set holds, nativeDespite not applied.
func linked(links []string, only map[string]bool) []string {
	var hit []string
	for _, d := range links {
		if only[d] {
			hit = append(hit, d)
		}
	}
	return hit
}

// effective drops the packages nativeDespite excuses for pkg.
func effective(pkg string, hits []string) []string {
	skip := map[string]bool{}
	for _, n := range nativeDespite[rel(pkg)] {
		skip[module+"/"+n] = true
	}
	var out []string
	for _, h := range hits {
		if !skip[h] {
			out = append(out, h)
		}
	}
	return out
}

func setOf(s []string) map[string]bool {
	m := map[string]bool{}
	for _, v := range s {
		m[v] = true
	}
	return m
}

// native: for linux every package; else the packages whose link set holds no server-only package (nativeDespite applied).
func native(ls lister, goos string) ([]string, error) {
	only, err := serverOnly(ls)
	if err != nil {
		return nil, err
	}
	sets, err := linkSets(ls, goos)
	if err != nil {
		return nil, err
	}
	onlySet := setOf(only)
	var out []string
	for p, links := range sets {
		if goos == "linux" || len(effective(p, linked(links, onlySet))) == 0 {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("pkgsets: no native package for %s: the selection is broken", goos)
	}
	sort.Strings(out)
	return out, nil
}

// check returns one line per violation: for darwin and windows, a package some client links (go list -deps of clients
// under that goos) that is not native there, and a stale nativeDespite entry.
func check(ls lister) ([]string, error) {
	only, err := serverOnly(ls)
	if err != nil {
		return nil, err
	}
	onlySet := setOf(only)
	var out []string
	used := map[string]bool{} // "pkg name" pairs an entry excuses on some system
	for _, goos := range []string{"darwin", "windows"} {
		sets, err := linkSets(ls, goos)
		if err != nil {
			return nil, err
		}
		// An entry is used when native applies it: any package of ./..., client-linked or not.
		for p, links := range sets {
			for _, h := range linked(links, onlySet) {
				used[rel(p)+" "+rel(h)] = true
			}
		}
		cl, err := clientDeps(ls, goos)
		if err != nil {
			return nil, err
		}
		for _, p := range sortedKeys(cl) {
			links, ok := sets[p]
			if !ok {
				return nil, fmt.Errorf("pkgsets: %s is linked by a client for %s but is not in the package list", p, goos)
			}
			hits := linked(links, onlySet)
			if bad := effective(p, hits); len(bad) > 0 {
				out = append(out, fmt.Sprintf("platform_violation=%s [%s] is linked by a client and its tests link %s", p, goos, strings.Join(bad, ", ")))
			}
		}
	}
	var keys []string
	for k := range nativeDespite {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, pkg := range keys {
		for _, n := range nativeDespite[pkg] {
			if !onlySet[module+"/"+n] || !used[pkg+" "+n] {
				out = append(out, fmt.Sprintf("platform_violation=stale nativeDespite entry %s: %s (the package no longer links it, or it is no longer server-only)", pkg, n))
			}
		}
	}
	return out, nil
}

var prePushDirsLine = regexp.MustCompile(`(?m)^SERVER_ONLY_DIRS=\(([^)\n]*)\)[ \t]*$`)

// checkPrePush compares the SERVER_ONLY_DIRS array of scripts/pre-push.sh (text) with the server-only packages (only,
// import paths): one line for a directory the array lacks and one for a directory it names that is not server-only.
func checkPrePush(text string, only []string) []string {
	m := prePushDirsLine.FindAllStringSubmatch(text, -1)
	if len(m) != 1 {
		return []string{fmt.Sprintf("platform_violation=scripts/pre-push.sh must hold exactly one SERVER_ONLY_DIRS line, found %d", len(m))}
	}
	have := setOf(strings.Fields(m[0][1]))
	want := map[string]bool{}
	for _, p := range only {
		want[rel(p)] = true
	}
	var out []string
	for _, d := range sortedKeys(want) {
		if !have[d] {
			out = append(out, fmt.Sprintf("platform_violation=scripts/pre-push.sh SERVER_ONLY_DIRS lacks %s", d))
		}
	}
	for _, d := range sortedKeys(have) {
		if !want[d] {
			out = append(out, fmt.Sprintf("platform_violation=scripts/pre-push.sh SERVER_ONLY_DIRS names %s, which is not server-only", d))
		}
	}
	return out
}

// format prints import paths, or with dirs "./relative/dir" ("." for the root).
func format(pkgs []string, dirs bool) []string {
	out := make([]string, len(pkgs))
	for i, p := range pkgs {
		switch {
		case !dirs:
			out[i] = p
		case p == module:
			out[i] = "."
		default:
			out[i] = "./" + rel(p)
		}
	}
	return out
}
