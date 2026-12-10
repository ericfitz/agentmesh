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
	p := Principal{IdentityID: 3, Name: "alice", Kind: Agent, Admin: true, ScopeID: &scope, TokenExpiresAt: time.Unix(100, 0).UTC()}
	got, ok := PrincipalFrom(WithPrincipal(context.Background(), p))
	if !ok || got.IdentityID != 3 || got.Name != "alice" || got.Kind != Agent || !got.Admin ||
		got.ScopeID != &scope || !got.TokenExpiresAt.Equal(p.TokenExpiresAt) {
		t.Fatalf("PrincipalFrom = %+v, %v; want %+v", got, ok, p)
	}
}
