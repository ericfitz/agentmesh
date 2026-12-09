package main

import "testing"

func TestRun_RefusesBadArgs(t *testing.T) {
	get := func(string) string { return "" }
	for _, args := range [][]string{nil, {"1"}, {"x", "u"}, {"0", "u"}, {"70000", "u"}, {"5432", "u", "UNSET"}, {"1", "u", "V", "extra"}} {
		if out, code := run(args, get); code != 2 {
			t.Errorf("run(%q) = %q, %d; want usage error 2", args, out, code)
		}
	}
}

func TestRun_NoServer(t *testing.T) {
	// Port 1 on loopback refuses: a dial error, reported without a code.
	if out, code := run([]string{"1", "u"}, func(string) string { return "" }); code != 1 || out != "error (no server code)" {
		t.Errorf("run = %q, %d", out, code)
	}
}
