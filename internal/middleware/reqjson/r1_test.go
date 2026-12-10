package reqjson_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/middleware/reqjson"
	"github.com/ericfitz/agentmesh/internal/problem"
)

func TestShape(t *testing.T) {
	send := bodySchema(t, "sendMessage")
	ch := bodySchema(t, "createChannel")
	tags := `{"content":"x","tags":[` + strings.Repeat(`"",`, 10) + `""]}`
	deep := `{"content":"x","metadata":{"a":` + strings.Repeat("[", 50) + strings.Repeat("]", 50) + `}}`
	for _, tc := range []struct {
		s    string
		raw  string
		want []problem.MemberError
	}{
		{"send", `{"content":"x","tags":["a"],"metadata":{"k":"v"}}`, nil},
		{"send", tags, []problem.MemberError{{Member: "tags", Reason: "too_many"}}},
		{"send", deep, []problem.MemberError{{Member: "metadata", Reason: "wrong_type"}}},
		{"send", `{"content":["x"]}`, []problem.MemberError{{Member: "content", Reason: "wrong_type"}}},
		{"send", `{"content":"x","origin":[1]}`, []problem.MemberError{{Member: "origin", Reason: "wrong_type"}}},
		{"ch", `{"name":"a","kind":"chat","acl":[0,0]}`, nil},
		{"ch", `{"name":"a","kind":"chat","acl":[{"permissions":["read","read","read","read","read"]}]}`, []problem.MemberError{{Member: "acl[0].permissions", Reason: "too_many"}}},
		{"ch", `{"name":"a","kind":"chat","acl":[[1]]}`, []problem.MemberError{{Member: "acl[0]", Reason: "wrong_type"}}},
		{"ch", `{"name":"a","kind":"chat","acl":[` + strings.Repeat(`{},`, 100) + `{}]}`, []problem.MemberError{{Member: "acl", Reason: "too_many"}}},
	} {
		s := send
		if tc.s == "ch" {
			s = ch
		}
		if got := reqjson.Shape(s, []byte(tc.raw)); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%.80s: %v, want %v", tc.raw, got, tc.want)
		}
	}
	upd := bodySchema(t, "updateTask")
	if got := reqjson.Shape(upd, []byte(`{"owner":[1]}`)); !reflect.DeepEqual(got, []problem.MemberError{{Member: "owner", Reason: "wrong_type"}}) {
		t.Errorf("oneOf scalar given an array: %v", got)
	}
	if got := reqjson.Shape(upd, []byte(`{"owner":7,"metadata":null,"references":[{"type":"relates_to","task":1}]}`)); got != nil {
		t.Errorf("valid update: %v", got)
	}
}

func TestCheckDuplicates(t *testing.T) {
	for raw, want := range map[string][]problem.MemberError{
		`{"a":1,"b":{"a":1},"c":[{"a":1},{"a":2}]}`:                                nil,
		`{"kind":"chat","kind":"tasks"}`:                                           {{Member: "kind", Reason: "duplicate"}},
		`{"kind":"tasks","kind":"chat"}`:                                           {{Member: "kind", Reason: "duplicate"}},
		`{"acl":[{"group":"everyone","group":"admins"}]}`:                          {{Member: "acl[0].group", Reason: "duplicate"}},
		`{"acl":[{"x":1},{"group":"admins","permissions":[],"group":"everyone"}]}`: {{Member: "acl[1].group", Reason: "duplicate"}},
	} {
		if got := reqjson.CheckDuplicates([]byte(raw)); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", raw, got, want)
		}
	}
}
