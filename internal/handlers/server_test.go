package handlers

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/chat"
	"github.com/ericfitz/agentmesh/internal/handlers/delivery"
	"github.com/ericfitz/agentmesh/internal/handlers/identity"
	"github.com/ericfitz/agentmesh/internal/handlers/memories"
	"github.com/ericfitz/agentmesh/internal/handlers/search"
	"github.com/ericfitz/agentmesh/internal/handlers/tasks"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

// methodImplemented reports whether Server's method for name is not the
// Unimplemented one: it answers something other than the exact
// not_implemented problem of its operation. A real handler given an empty
// request may panic; that, too, means it is not Unimplemented's.
func methodImplemented(t *testing.T, srv Server, m reflect.Method) (implemented bool) {
	t.Helper()
	defer func() {
		if recover() != nil {
			implemented = true
		}
	}()
	id := strings.ToLower(m.Name[:1]) + m.Name[1:]
	out := reflect.ValueOf(srv).MethodByName(m.Name).Call([]reflect.Value{
		reflect.ValueOf(context.Background()), reflect.Zero(m.Type.In(1)),
	})
	err, _ := out[1].Interface().(error)
	pe, ok := errors.AsType[*problem.Error](err)
	return !ok || pe.Code != problem.NotImplemented || pe.Detail != "The operation "+opmeta.SnakeName(id)+" is not implemented."
}

// An operationId is in Implemented() exactly when Server's method for it is
// not promoted from Unimplemented.
func TestHandlers_ImplementedMatchesMethods(t *testing.T) {
	impl, err := Implemented()
	if err != nil {
		t.Fatal(err)
	}
	srv := New(identity.Handlers{}, chat.Handlers{}, delivery.Handlers{}, tasks.Handlers{}, memories.Handlers{}, search.Handlers{})
	st := reflect.TypeFor[api.StrictServerInterface]()
	got := map[string]bool{}
	for i := range st.NumMethod() {
		m := st.Method(i)
		id := strings.ToLower(m.Name[:1]) + m.Name[1:]
		if methodImplemented(t, srv, m) {
			got[id] = true
		}
	}
	if !reflect.DeepEqual(got, impl) {
		t.Errorf("methods implemented %v, Implemented() %v", got, impl)
	}
	for id := range impl {
		if !slices.Contains(api.OperationIDs(), id) {
			t.Errorf("Implemented() names %s, which is no operationId", id)
		}
	}
}

func TestHandlers_DuplicateOperation(t *testing.T) {
	if _, err := union([]string{"getLiveness"}, []string{"whoami"}, []string{"whoami"}); err == nil || !strings.Contains(err.Error(), "whoami") {
		t.Errorf("union err = %v, want one naming whoami", err)
	}
	// Through Implemented(): two streams' lists naming whoami.
	oldI, oldC := identity.Implemented, chat.Implemented
	t.Cleanup(func() { identity.Implemented, chat.Implemented = oldI, oldC })
	identity.Implemented, chat.Implemented = []string{"whoami"}, []string{"whoami"}
	if m, err := Implemented(); err == nil || !strings.Contains(err.Error(), "whoami") || m != nil {
		t.Errorf("Implemented() = %v, %v, want an error naming whoami", m, err)
	}
	// A stream may not list getLiveness either: the server owns it.
	identity.Implemented, chat.Implemented = []string{"getLiveness"}, nil
	if _, err := Implemented(); err == nil {
		t.Error("a stream listing getLiveness was accepted")
	}
	// An id that is no operation is refused.
	identity.Implemented = []string{"frobnicate"}
	if _, err := Implemented(); err == nil || !strings.Contains(err.Error(), "frobnicate") {
		t.Errorf("err = %v, want one naming frobnicate", err)
	}
}

// The unsupported list holds for any stream state: it is the handler packages'
// lists in order, and every entry names an operation Implemented reports.
func TestHandlers_Unsupported(t *testing.T) {
	want := slices.Concat(identity.Unsupported, chat.Unsupported, delivery.Unsupported)
	if got := Unsupported(); len(got)+len(want) != 0 && !reflect.DeepEqual(got, want) {
		t.Errorf("Unsupported() = %v, want %v", got, want)
	}
	impl, err := Implemented()
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range Unsupported() {
		if !impl[in.Operation] {
			t.Errorf("unsupported entry %v names an operation that is not implemented", in)
		}
	}
}
