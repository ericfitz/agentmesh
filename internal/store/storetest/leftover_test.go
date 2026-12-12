package storetest

import (
	"database/sql/driver"
	"slices"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// TestOtherRunNames: every row is read once, the first included; a role
// without a user is listed; the run's own names are not.
func TestOtherRunNames(t *testing.T) {
	rc := newRecordingConnector("x")
	rc.rows["user_role_privs"] = [][]driver.Value{
		{"amtest_r0000000aaaa_o", "u"}, // a leftover, in the first row
		{"amtest_r0000000mine_o", "u"},
		{"amtest_r0000000bbbb_g", "r"}, // a role without a user
		{"amtest_r0000000mine_g", "r"},
	}
	a := newOraAdmin(rc)
	defer func() { _ = a.close() }()
	forceChecked(t, a.p)
	got, err := otherRunNames(t.Context(), a.p, dialect.Oracle, "r0000000mine")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"amtest_r0000000aaaa_o", "amtest_r0000000bbbb_g"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
