package mcpserver

import (
	"slices"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/ericfitz/agentmesh/internal/bus"
)

// taskStatusSchema is the input schema inferred for T with the status member
// restricted to bus.TaskStatuses, the same enum the wire carries
// (api/openapi.yaml TaskStatus), plus null where the member is a pointer. It panics on a type without a status member:
// a programming error caught when the server is built.
func taskStatusSchema[T any]() *jsonschema.Schema {
	sc, err := jsonschema.For[T](nil)
	if err != nil {
		panic("mcpserver: schema: " + err.Error())
	}
	st := sc.Properties["status"]
	if st == nil {
		panic("mcpserver: schema without a status member")
	}
	for _, m := range bus.TaskStatuses() {
		st.Enum = append(st.Enum, m)
	}
	// A pointer member infers null as a type; null means absent there, so the
	// enum keeps it legal. A plain string member stays non-null.
	if st.Type == "null" || slices.Contains(st.Types, "null") {
		st.Enum = append(st.Enum, nil)
	}
	return sc
}
