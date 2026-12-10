package reqjson_test

import (
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/middleware/reqjson"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// deepSiblings is the security re-review's shape: 52 siblings, each 9990
// arrays deep, under a map member (about 1 MiB).
func deepSiblings() []byte {
	d := strings.Repeat("[", 9990) + strings.Repeat("]", 9990)
	return []byte(`{"content":"x","metadata":{"a":[` + strings.TrimSuffix(strings.Repeat(d+",", 52), ",") + `]}}`)
}

// allocated is the bytes f allocates.
func allocated(f func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	f()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

func TestCheckDuplicates_Alloc(t *testing.T) {
	body := deepSiblings()
	if n := allocated(func() { reqjson.CheckDuplicates(body) }); n > 64<<20 {
		t.Errorf("CheckDuplicates allocated %d MB", n>>20)
	}
	// The path of a duplicate is still built.
	if got := reqjson.CheckDuplicates([]byte(`{"a":[[{"b":1}],[{"c":1,"c":2}]]}`)); !reflect.DeepEqual(got, []problem.MemberError{{Member: "a[1][0].c", Reason: "duplicate"}}) {
		t.Errorf("nested duplicate: %v", got)
	}
}

func TestValidText(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"a":"plain"}`:    true,
		`{"a":"😀"}`:        true,
		`{"a":"\\ud800"}`:  true, // an escaped backslash, then text
		`{"a":"�"}`:        true,
		`{"a":"a\ud800b"}`: false,
		`{"a":"a\udc00b"}`: false,
		`{"a":"\ud800"}`:   false,
		`{"a":"\ud800A"}`:  false,
		`{"\udfff":1}`:     false,
	} {
		if got := reqjson.ValidText([]byte(raw)); got != want {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
}

func TestShape_Deterministic(t *testing.T) {
	s := bodySchema(t, "sendMessage")
	raw := []byte(`{"content":["x"],"metadata":[1],"origin":[1],"subject":[1],"tags":{}}`)
	want := reqjson.Shape(s, raw)
	if len(want) != 1 || want[0].Member != "content" {
		t.Fatalf("first violation %v, want content", want)
	}
	for range 50 {
		if got := reqjson.Shape(s, raw); !reflect.DeepEqual(got, want) {
			t.Fatalf("%v then %v", want, got)
		}
	}
}
