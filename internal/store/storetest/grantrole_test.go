package storetest

import (
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func TestGrantOwnerRole_Refusals(t *testing.T) {
	pgEnv := &Env{Engine: dialect.Postgres, admin: &pgAdmin{}, extras: []ExtraOwner{{Name: "amtest_x1"}}}
	for _, c := range []struct {
		name   string
		env    *Env
		member string
		want   string
	}{
		{"oracle", &Env{Engine: dialect.Oracle, extras: []ExtraOwner{{Name: "amtest_x1"}}}, "amtest_x1", "oracle has no role membership to grant"},
		{"not an extra owner", pgEnv, "amtest_runtime", `"amtest_runtime" is not an extra owner of the run`},
		{"empty", pgEnv, "", `"" is not an extra owner of the run`},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, err := c.env.ownerRoleAdmin(c.member)
			if err == nil || a != nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("ownerRoleAdmin(%q) = %v, %v; want a refusal containing %q", c.member, a, err, c.want)
			}
		})
	}
	if a, err := pgEnv.ownerRoleAdmin("amtest_x1"); err != nil || a == nil {
		t.Fatalf("ownerRoleAdmin of an extra owner = %v, %v; want the admin", a, err)
	}
}
