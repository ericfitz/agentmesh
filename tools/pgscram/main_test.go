package main

import (
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	env := map[string]string{"PW": "SENTINEL-pw-7f3a"} //nolint:gosec // the test sentinel, not a credential
	get := func(k string) string { return env[k] }
	v, err := run([]string{"PW"}, get)
	if err != nil || !strings.HasPrefix(v, "SCRAM-SHA-256$4096:") || strings.Contains(v, env["PW"]) {
		t.Errorf("run = %q, %v", v, err)
	}
	for _, args := range [][]string{nil, {"PW", "X"}, {"pw"}, {"UNSET"}} {
		if _, err := run(args, get); err == nil {
			t.Errorf("run(%q) succeeded", args)
		}
	}
}
