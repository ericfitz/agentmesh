package kit

import (
	"errors"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// LockCaller fails closed: a missing id (idrow.LockAll omits it silently), a
// retired caller and the server identity each end in an error and the zero
// principal, never the caller's own.
func TestRebuild_FailsClosed(t *testing.T) {
	exp := time.Now().Add(time.Hour)
	p := access.NewPrincipal(7, "stale", access.Agent, true, nil, exp)
	scope := int64(3)
	live := access.NewIdentityView(7, "a", access.Agent, false, &scope, false)
	other := access.NewIdentityView(9, "b", access.Human, false, nil, false)

	got, others, err := rebuild(p, map[int64]access.IdentityView{7: live, 9: other}, []int64{9})
	gotScope, hasScope := got.ScopeID()
	if err != nil || got.Admin() || got.Name() != "a" || !hasScope || gotScope != 3 || !got.TokenExpiresAt().Equal(exp) || others[9].Name() != "b" {
		t.Errorf("a live caller: %+v %v %v (the admin flag and name come from the locked row)", got, others, err)
	}

	cases := []struct {
		name   string
		rows   map[int64]access.IdentityView
		others []int64
		want   error
		code   problem.Code
	}{
		{"caller row missing", map[int64]access.IdentityView{9: other}, []int64{9}, ports.ErrNotFound, ""},
		{"other row missing", map[int64]access.IdentityView{7: live}, []int64{9}, ports.ErrNotFound, ""},
		{"non-positive other", map[int64]access.IdentityView{7: live}, []int64{0}, ports.ErrNotFound, ""},
		{"retired caller", map[int64]access.IdentityView{7: access.NewIdentityView(7, "a", access.Agent, false, nil, true)}, nil, nil, problem.Unauthenticated},
		{"server identity", map[int64]access.IdentityView{7: access.NewIdentityView(7, "server", access.Server, false, nil, false)}, nil, nil, problem.Unauthenticated},
	}
	for _, tc := range cases {
		got, others, err := rebuild(p, tc.rows, tc.others)
		if err == nil || got != (access.Principal{}) || others != nil {
			t.Errorf("%s: %+v %v %v, want the zero principal and an error", tc.name, got, others, err)
			continue
		}
		if tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
		if tc.code != "" {
			if pe, ok := errors.AsType[*problem.Error](err); !ok || pe.Code != tc.code {
				t.Errorf("%s: err = %v, want a %s problem", tc.name, err, tc.code)
			}
		}
	}
	// With no store the call itself fails closed too.
	if got, _, err := LockCaller(t.Context(), Deps{}, nil, p); err == nil || got != (access.Principal{}) {
		t.Errorf("LockCaller without a store: %+v %v", got, err)
	}
}
