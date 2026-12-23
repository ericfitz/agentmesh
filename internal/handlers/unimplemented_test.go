package handlers

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/opmeta"
	"github.com/ericfitz/agentmesh/internal/problem"
)

func TestUnimplemented_EveryMethod(t *testing.T) {
	iface := reflect.TypeFor[api.StrictServerInterface]()
	v := reflect.ValueOf(Unimplemented{})
	ids := api.OperationIDs()
	if iface.NumMethod() != len(ids) {
		t.Fatalf("%d methods, %d operationIds", iface.NumMethod(), len(ids))
	}
	for i := range iface.NumMethod() {
		m := iface.Method(i)
		id := strings.ToLower(m.Name[:1]) + m.Name[1:]
		if !slices.Contains(ids, id) {
			t.Errorf("%s: %s is no operationId", m.Name, id)
			continue
		}
		out := v.MethodByName(m.Name).Call([]reflect.Value{
			reflect.ValueOf(context.Background()), reflect.Zero(m.Type.In(1)),
		})
		if !out[0].IsNil() {
			t.Errorf("%s returned a response", m.Name)
		}
		err, _ := out[1].Interface().(error)
		var pe *problem.Error
		if !errors.As(err, &pe) {
			t.Errorf("%s returned %v, want a *problem.Error", m.Name, err)
			continue
		}
		want := "The operation " + opmeta.SnakeName(id) + " is not implemented."
		if pe.Code != problem.NotImplemented || pe.Detail != want {
			t.Errorf("%s = %+v, want not_implemented %q", m.Name, pe, want)
		}
	}
}

func TestServer_GetLiveness(t *testing.T) {
	resp, err := Server{}.GetLiveness(context.Background(), api.GetLivenessRequestObject{})
	if err != nil || resp == nil {
		t.Fatalf("GetLiveness = %v, %v", resp, err)
	}
	impl, err := Implemented()
	if err != nil {
		t.Fatal(err)
	}
	if !impl["getLiveness"] {
		t.Errorf("Implemented() = %v, want getLiveness in it", impl)
	}
}
