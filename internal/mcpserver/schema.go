package mcpserver

import (
	"slices"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/ericfitz/agentmesh/internal/bus"
)

// inferred returns the input schema inferred for T. It panics on an error:
// a programming error caught when the server is built.
func inferred[T any]() *jsonschema.Schema {
	sc, err := jsonschema.For[T](nil)
	if err != nil {
		panic("mcpserver: schema: " + err.Error())
	}
	return sc
}

// member returns the named property of sc; it panics when there is none.
func member(sc *jsonschema.Schema, name string) *jsonschema.Schema {
	p := sc.Properties[name]
	if p == nil {
		panic("mcpserver: schema without a " + name + " member")
	}
	return p
}

// setEnum restricts s to values, plus null where the member is a pointer: a
// pointer member infers null as a type, and null means absent there, so the
// enum keeps it legal. A plain string member stays non-null.
func setEnum(s *jsonschema.Schema, values []string) {
	s.Enum = s.Enum[:0]
	for _, v := range values {
		s.Enum = append(s.Enum, v)
	}
	if s.Type == "null" || slices.Contains(s.Types, "null") {
		s.Enum = append(s.Enum, nil)
	}
}

// taskStatusSchema is the input schema inferred for T with the status member
// restricted to bus.TaskStatuses, the same enum the wire carries
// (api/openapi.yaml TaskStatus). It panics on a type without a status member:
// a programming error caught when the server is built.
func taskStatusSchema[T any]() *jsonschema.Schema {
	sc := inferred[T]()
	setEnum(member(sc, "status"), bus.TaskStatuses())
	return sc
}

// Enum sources: the wire enums of api/openapi.yaml (ChannelKind, Permission,
// the subscribe from, the search mode; literals, because the access rule
// test keeps bus.Kind constants out of initializers) and bus.SettableStatusTags.
var (
	channelKinds = []string{"ordinary", "memory", "tasks"}
	permissions  = []string{"read", "write", "admin"}
	fromValues   = []string{"now", "oldest"}
	searchModes  = []string{"text", "semantic", "both"}
)

func statusTags() []string {
	var out []string
	for _, t := range bus.SettableStatusTags() {
		out = append(out, string(t))
	}
	return out
}

// aclSchema restricts the permissions of every entry of the ACL list member
// (items.permissions.items) to the Permission enum.
func aclSchema(sc *jsonschema.Schema, list string) {
	items := member(sc, list).Items
	if items == nil {
		panic("mcpserver: schema without " + list + " items")
	}
	perms := member(items, "permissions").Items
	if perms == nil {
		panic("mcpserver: schema without permissions items")
	}
	setEnum(perms, permissions)
}

func createChannelSchema() *jsonschema.Schema {
	sc := inferred[createChannelIn]()
	setEnum(member(sc, "kind"), channelKinds)
	aclSchema(sc, "acl")
	return sc
}

func setACLSchema() *jsonschema.Schema {
	sc := inferred[setACLIn]()
	aclSchema(sc, "entries")
	return sc
}

func subscribeSchema() *jsonschema.Schema {
	sc := inferred[subscribeIn]()
	setEnum(member(sc, "from"), fromValues)
	return sc
}

func searchSchema() *jsonschema.Schema {
	sc := inferred[searchIn]()
	setEnum(member(sc, "mode"), searchModes)
	return sc
}

func setStatusSchema() *jsonschema.Schema {
	sc := inferred[setStatusIn]()
	setEnum(member(sc, "tag"), statusTags())
	return sc
}
