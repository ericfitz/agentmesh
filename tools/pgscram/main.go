// Command pgscram prints the SCRAM-SHA-256 verifier of the password held in
// the environment variable it is given, so that a role's password can be set
// without the password appearing in an argument, a statement or a log:
//
//	go run ./tools/pgscram NAME
package main

import (
	"fmt"
	"os"
	"regexp"

	"github.com/ericfitz/agentmesh/internal/store/pg"
)

var namePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

func main() {
	v, err := run(os.Args[1:], os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pgscram:", err)
		os.Exit(1)
	}
	fmt.Println(v)
}

func run(args []string, getenv func(string) string) (string, error) {
	if len(args) != 1 {
		return "", fmt.Errorf("usage: pgscram NAME (the environment variable holding the password)")
	}
	if !namePattern.MatchString(args[0]) {
		return "", fmt.Errorf("%q is not an environment variable name of the form [A-Z][A-Z0-9_]*", args[0])
	}
	pw := getenv(args[0])
	if pw == "" {
		return "", fmt.Errorf("the environment variable %s is not set or empty", args[0])
	}
	return pg.ScramVerifier(pw)
}
