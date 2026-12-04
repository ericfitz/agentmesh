// Command pkgsets computes the server-only and native package sets from `go list` (ADR 0030 addendum, 2026-12-04).
//
//	pkgsets server-only [-dirs]
//	pkgsets native [-goos G] [-dirs]
//	pkgsets check   (client packages native, nativeDespite not stale, scripts/pre-push.sh SERVER_ONLY_DIRS current)
//
// Exit 0; 1 a violation (check); 2 usage, a go list failure or an empty set.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

var rootDir string

// goList is the real lister: the caller's environment plus GOOS and CGO_ENABLED=0, run at the module root.
func goList(goos string, args ...string) ([]byte, error) {
	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), "GOOS="+goos, "CGO_ENABLED=0")
	cmd.Dir = rootDir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go %s (GOOS=%s): %v: %s", strings.Join(args, " "), goos, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// readPrePush returns the text of scripts/pre-push.sh (a variable so tests of the fake module can replace it).
var readPrePush = func() (string, error) {
	b, err := os.ReadFile(filepath.Join(rootDir, "scripts", "pre-push.sh"))
	return string(b), err
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, goList)) }

func run(args []string, stdout, stderr io.Writer, ls lister) int {
	usage := func(msg string) int {
		_, _ = fmt.Fprintf(stderr, "pkgsets: %s\nusage: pkgsets server-only [-dirs] | native [-goos G] [-dirs] | check\n", msg)
		return 2
	}
	if len(args) == 0 {
		return usage("no command")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	dirs := new(bool)
	if args[0] != "check" {
		dirs = fs.Bool("dirs", false, "print ./relative/dir in place of import paths")
	}
	var goos *string
	if args[0] == "native" {
		goos = fs.String("goos", "", "the system (default: go env GOOS)")
	}
	switch args[0] {
	case "server-only", "native", "check":
	default:
		return usage("unknown command " + args[0])
	}
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return usage("unexpected argument " + fs.Arg(0))
	}
	fail := func(err error) int { _, _ = fmt.Fprintln(stderr, err); return 2 }
	switch args[0] {
	case "server-only":
		p, err := serverOnly(ls)
		if err != nil {
			return fail(err)
		}
		printAll(stdout, format(p, *dirs))
	case "native":
		g := *goos
		if g == "" {
			g = os.Getenv("GOOS")
			if g == "" {
				g = runtime.GOOS
			}
		}
		if !validGOOS[g] {
			return usage("unsupported -goos " + g)
		}
		p, err := native(ls, g)
		if err != nil {
			return fail(err)
		}
		printAll(stdout, format(p, *dirs))
	case "check":
		v, err := check(ls)
		if err != nil {
			return fail(err)
		}
		only, err := serverOnly(ls)
		if err != nil {
			return fail(err)
		}
		text, err := readPrePush()
		if err != nil {
			return fail(err)
		}
		v = append(v, checkPrePush(text, only)...)
		if len(v) > 0 {
			printAll(stdout, v)
			return 1
		}
		nd, err := native(ls, "darwin")
		if err != nil {
			return fail(err)
		}
		nw, err := native(ls, "windows")
		if err != nil {
			return fail(err)
		}
		_, _ = fmt.Fprintf(stdout, "platform_ok=1 server_only=%d native_darwin=%d native_windows=%d\n", len(only), len(nd), len(nw))
	}
	return 0
}

var validGOOS = map[string]bool{"linux": true, "darwin": true, "windows": true}

func printAll(w io.Writer, lines []string) {
	for _, l := range lines {
		_, _ = fmt.Fprintln(w, l)
	}
}

func init() {
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err == nil {
		if m := strings.TrimSpace(string(out)); m != "" && m != os.DevNull {
			rootDir = filepath.Dir(m)
		}
	}
}
