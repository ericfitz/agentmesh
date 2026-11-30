package provenance

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestSpecSignedExampleHeader: the `signed` example of api/openapi.yaml has the
// header a real blob has (typ is Type, x5t#S256 present).
func TestSpecSignedExampleHeader(t *testing.T) {
	raw, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?m)^        signed:\n(?:.*\n){2}\s+example: (\S+)$`)
	m := re.FindSubmatch(raw)
	if m == nil {
		t.Fatal("signed example not found")
	}
	seg, _, _ := strings.Cut(string(m[1]), ".")
	hb, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		t.Fatal(err)
	}
	var h map[string]string
	if err := json.Unmarshal(hb, &h); err != nil {
		t.Fatal(err)
	}
	if h["typ"] != Type || h["x5t#S256"] == "" || h["alg"] != "EdDSA" {
		t.Fatalf("example header %v, want typ %q with x5t#S256", h, Type)
	}
}
