package storetest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const tnsFixture = `# a comment line
fakedb1_tp = (description= (retry_count=20)(retry_delay=3)(address=(protocol=tcps)(port=1522)(host=tp.example.test))(connect_data=(service_name=fake_tp.example.test))(security=(ssl_server_dn_match=yes)))

fakedb1_tpurgent =
  (description=
    (address=(protocol=tcps)(port=1522)(host=urgent.example.test))
    (connect_data=(service_name=fake_tpurgent.example.test))
  )

FAKEDB1_LOW = (description=(address=(protocol=tcps)(port=1522)(host=low.example.test))(connect_data=(service_name=fake_low.example.test)))
`

func writeTNS(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tnsnames.ora"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestResolveAlias(t *testing.T) {
	dir := writeTNS(t, tnsFixture)
	for _, tc := range []struct{ alias, host, notHost string }{
		{"fakedb1_tp", "tp.example.test", "urgent.example.test"},
		{"FAKEDB1_TP", "tp.example.test", "urgent.example.test"},
		{"fakedb1_tpurgent", "urgent.example.test", "(host=tp.example.test)"},
		{"fakedb1_low", "low.example.test", "tp.example.test"},
	} {
		d, err := ResolveAlias(dir, tc.alias)
		if err != nil {
			t.Errorf("%s: %v", tc.alias, err)
			continue
		}
		if !strings.Contains(d, tc.host) || strings.Contains(d, tc.notHost) {
			t.Errorf("%s: descriptor %q, want the entry of host %s", tc.alias, d, tc.host)
		}
		if !strings.HasPrefix(d, "(") || !strings.HasSuffix(d, ")") || strings.ContainsAny(d, "\n\r") {
			t.Errorf("%s: descriptor %q is not one whole parenthesized entry", tc.alias, d)
		}
	}
	// The multi-line entry is returned whole.
	d, err := ResolveAlias(dir, "fakedb1_tpurgent")
	if err == nil && (!strings.Contains(d, "service_name=fake_tpurgent.example.test") || strings.Count(d, "(") != strings.Count(d, ")")) {
		t.Errorf("the multi-line entry is not whole: %q", d)
	}

	refusals := []struct {
		name, body, alias, want string
	}{
		{"absent alias", tnsFixture, "fakedb1_high", "fakedb1_high"},
		{"prefix of a name", tnsFixture, "fakedb1_tpu", "fakedb1_tpu"},
		{"defined twice", tnsFixture + "fakedb1_tp = (description=(address=(host=other.example.test)))\n", "fakedb1_tp", "fakedb1_tp"},
		{"unbalanced", "fakedb1_tp = (description=(address=(host=tp.example.test))\n", "fakedb1_tp", "tnsnames.ora"},
	}
	for _, r := range refusals {
		d, err := ResolveAlias(writeTNS(t, r.body), r.alias)
		if err == nil {
			t.Errorf("%s: resolved to %q", r.name, d)
			continue
		}
		if !strings.Contains(err.Error(), r.want) || strings.Contains(err.Error(), "example.test") {
			t.Errorf("%s: error %q should name %q and no host", r.name, err, r.want)
		}
	}
	if _, err := ResolveAlias(t.TempDir(), "fakedb1_tp"); err == nil || !strings.Contains(err.Error(), "tnsnames.ora") {
		t.Errorf("missing file: %v, want an error naming tnsnames.ora", err)
	}
}
