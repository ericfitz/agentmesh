package access

import (
	"context"
	"testing"
	"time"
)

func TestPrincipalContext(t *testing.T) {
	if _, ok := PrincipalFrom(context.Background()); ok {
		t.Fatal("PrincipalFrom on a bare context reports a principal")
	}
	scope := int64(7)
	p := Principal{identityID: 3, name: "alice", kind: Agent, admin: true, scopeID: &scope, tokenExpiresAt: time.Unix(100, 0).UTC()}
	got, ok := PrincipalFrom(WithPrincipal(context.Background(), p))
	if !ok || got.identityID != 3 || got.name != "alice" || got.kind != Agent || !got.admin ||
		got.scopeID != &scope || !got.tokenExpiresAt.Equal(p.tokenExpiresAt) {
		t.Fatalf("PrincipalFrom = %+v, %v; want %+v", got, ok, p)
	}
}
