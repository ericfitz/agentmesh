//go:build apitest

package apitest

import (
	"fmt"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

// Grant is the ACL entry that gives a the permissions named.
func Grant(t *testing.T, a fixture.Agent, perms ...string) access.Entry {
	t.Helper()
	e, err := channels.CreationEntry(a.ID, "", perms)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// Call sends the request as a, wants the status and returns the answer's object.
func Call(t *testing.T, in *Instance, a fixture.Agent, want int, method, path string, body any, hdr ...string) map[string]any {
	t.Helper()
	var out map[string]any
	if status := in.JSON(t, method, path, &a, body, &out, hdr...); status != want {
		t.Fatalf("%s HTTP %d %v %v, want %d", method, status, out["code"], out["errors"], want)
	}
	return out
}

// Count is the number that query, formatted with args, reads as the schema's owner.
func Count(t *testing.T, in *Instance, query string, args ...any) (n int) {
	t.Helper()
	if err := in.Env.Owner.QueryRowContext(t.Context(), fmt.Sprintf(query, args...)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
