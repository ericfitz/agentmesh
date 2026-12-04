package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/version"
)

func TestRunVersion(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"version"}, nil, strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errb.String())
	}
	if out.String() != version.Version+"\n" {
		t.Fatalf("stdout %q", out.String())
	}
}
