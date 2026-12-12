// Command adbsetup-helper stands in for tools/adbsetup in the self-test of
// scripts/provision-test-adb.sh, which builds it through ADBSETUP_PKG (honored
// in a self-test only). It records, in the file ADBSETUP_HELPER_LOG names, its
// own path, its arguments and the names (never the values) of the password
// variables it was given, prints one line, and exits with the status
// ADBSETUP_HELPER_EXIT chose (default 0).
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func main() {
	os.Exit(run(os.Args, os.Getenv))
}

func run(args []string, getenv func(string) string) int {
	code := 0
	if v := getenv("ADBSETUP_HELPER_EXIT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 125 {
			fmt.Fprintln(os.Stderr, "adbsetup-helper: ADBSETUP_HELPER_EXIT is not a status from 0 to 125")
			return 2
		}
		code = n
	}
	var b strings.Builder
	exe, err := os.Executable()
	if err != nil {
		exe = "unknown"
	}
	fmt.Fprintf(&b, "exe %s\n", exe)
	for _, a := range args[1:] {
		fmt.Fprintf(&b, "arg %s\n", a)
	}
	for _, name := range []string{"AGENTMESH_TEST_ADB_ADMIN_PW", "AGENTMESH_TEST_ADB_PW"} {
		if getenv(name) != "" {
			fmt.Fprintf(&b, "env %s\n", name)
		}
	}
	if log := getenv("ADBSETUP_HELPER_LOG"); log != "" {
		f, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600) //nolint:gosec // the self-test's own record file
		if err != nil {
			fmt.Fprintln(os.Stderr, "adbsetup-helper: cannot write the record")
			return 2
		}
		_, werr := f.WriteString(b.String() + "end\n")
		if cerr := f.Close(); werr != nil || cerr != nil {
			fmt.Fprintln(os.Stderr, "adbsetup-helper: cannot write the record")
			return 2
		}
	}
	fmt.Printf("adbsetup-helper: exiting with status %d\n", code)
	return code
}
