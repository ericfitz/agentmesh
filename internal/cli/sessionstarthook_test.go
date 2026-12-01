package cli

import (
	"context"
	"os"
	"os/user"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/testkit"

	"github.com/ericfitz/agentmesh/internal/mcpserver"
	"github.com/ericfitz/agentmesh/internal/profile"
)

func TestSessionStartHook(t *testing.T) {
	prev := currentUser
	currentUser = func() (*user.User, error) { return &user.User{Username: "eric"}, nil }
	t.Cleanup(func() { currentUser = prev })
	e := newTestEnv(t)
	ctx := context.Background()
	run := func(environ []string, stdin string) (int, string) {
		var so, se testkit.LockedBuffer
		code := RunSessionStartHook(ctx, nil, environ, strings.NewReader(stdin), &so, &se)
		return code, so.String()
	}

	// No identity resolves: silent, exit 0, one record in the hook log.
	e.writeProfile(t, profile.Profile{Name: "default", Mode: profile.ModeLocal})
	if code, out := run(e.Environ, `{"cwd":""}`); code != 0 || out != "" {
		t.Fatalf("no identity: exit %d stdout %q", code, out)
	}

	// An identity: the register steps, naming the profile and identity.
	withID := append(append([]string(nil), e.Environ...), "AGENTMESH_IDENTITY=pat")
	code, out := run(withID, `{"cwd":"","source":"startup"}`)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{`profile "default"`, `identity "pat"`, "without waiting to be asked", mcpserver.RegisterSteps, "using-agentmesh"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q: %s", want, out)
		}
	}

	// The OS login name: the MCP server refuses it (Decision 16), so silent.
	asLogin := append(append([]string(nil), e.Environ...), "AGENTMESH_IDENTITY=eric")
	if code, out := run(asLogin, `{"cwd":""}`); code != 0 || out != "" {
		t.Fatalf("OS login identity: exit %d stdout %q", code, out)
	}

	// Bad or empty input: silent, exit 0.
	for _, in := range []string{"not json", "", "[]"} {
		if code, out := run(withID, in); code != 0 || out != "" {
			t.Errorf("input %q: exit %d stdout %q", in, code, out)
		}
	}
	if log, err := os.ReadFile(hookLogPath(e.DataDir)); err != nil || !strings.Contains(string(log), `"stage":"resolve"`) {
		t.Fatalf("hook log lacks the resolve line: %v\n%s", err, log)
	}
}
