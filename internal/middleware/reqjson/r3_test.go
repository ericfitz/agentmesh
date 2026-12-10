package reqjson_test

import (
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/middleware/reqjson"
)

// deepDuplicate is a body near 1 MiB whose one duplicate sits 9000 objects
// deep under 100-byte keys, so its full path would be about 900 KB.
func deepDuplicate() []byte {
	k := `"` + strings.Repeat("k", 100) + `":`
	return []byte(strings.Repeat("{"+k, 9000) + `{"x":1,"x":2}` + strings.Repeat("}", 9001))
}

// TestCheckDuplicates_ReportAlloc: building the reported path of a deep
// duplicate costs at most the display limit, never the depth squared.
func TestCheckDuplicates_ReportAlloc(t *testing.T) {
	body := deepDuplicate()
	var got int
	if n := allocated(func() { got = len(reqjson.CheckDuplicates(body)) }); n > 64<<20 {
		t.Errorf("CheckDuplicates allocated %d MB on a deep duplicate", n>>20)
	}
	if got != 1 {
		t.Fatalf("deep duplicate not reported: %d errors", got)
	}
	m := reqjson.CheckDuplicates(body)[0].Member
	if len(m) <= reqjson.MaxPathBytes || len(m) > reqjson.MaxPathBytes+200 {
		t.Errorf("deep path is %d bytes; want just over %d (masked when echoed)", len(m), reqjson.MaxPathBytes)
	}
}
