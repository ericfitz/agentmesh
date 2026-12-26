package access

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

// The zero value of every sealed type denies (ADR 0005 Decision 30).
func TestSealed_ZeroValuesDeny(t *testing.T) {
	if (Decision{}).Allowed() || (Decision{}).Code() != "" || (Decision{}).Missing() != "" {
		t.Error("a zero Decision allows or carries a problem")
	}
	for op, req := range table {
		open := req == reqOpen
		d, err := Decide(nil, op, Facts{})
		if err != nil || d.Allowed() != open {
			t.Errorf("Decide(nil, %s, zero Facts) = %+v, %v; allowed only for an open row (%v)", op, d, err, open)
		}
		for _, p := range []*Principal{{}, new(Principal)} {
			d, err := Decide(p, op, Facts{})
			if d.Allowed() || !errors.Is(err, ErrBadPrincipal) {
				t.Errorf("Decide(zero Principal, %s) = %+v, %v; want ErrBadPrincipal and a denial", op, d, err)
			}
		}
		for _, call := range []func() (Decision, error){
			func() (Decision, error) { return DecideChannel(nil, op, ChannelView{}, nil, false, Settings{}) },
			func() (Decision, error) { return DecideChannel(&Principal{}, op, ChannelView{}, nil, true, Settings{}) },
			func() (Decision, error) { return DecideSession(nil, op, SessionView{}) },
			func() (Decision, error) { return DecideSession(&Principal{}, op, SessionView{}) },
		} {
			if d, _ := call(); d.Allowed() {
				t.Errorf("a decision for %s on zero values allows: %+v", op, d)
			}
		}
	}
	if FilterChannel(Principal{}, ChannelView{}, nil, true, Settings{}).Allowed() {
		t.Error("FilterChannel allows a zero principal")
	}
	if TaskTarget(Principal{}, false, ChannelView{}, []Entry{{}}, true, Settings{}).Allowed() {
		t.Error("TaskTarget allows a zero principal")
	}
	if MayRead(Principal{}, ChannelView{}, []Entry{{}}, Settings{}) {
		t.Error("MayRead allows a zero principal")
	}
	if got, want := (Principal{}), (Principal{}); got != want || got.Admin() || got.IdentityID() != 0 {
		t.Error("a zero Principal is not inert")
	}
	if _, ok := (IdentityView{}).ScopeID(); ok || (IdentityView{}).Admin() || (IdentityView{}).Retired() {
		t.Error("a zero IdentityView carries a scope or the administrator flag")
	}
	if _, has := (ChannelView{}).Owner(); has {
		t.Error("a zero ChannelView has an owner")
	}
	if (Settings{}).Inboxes() || (Settings{}).ChannelCreationOpen() {
		t.Error("zero Settings is not the most restrictive")
	}
	if (RegTokenView{}).Valid() || (ServerTokenView{}).Found() || (SessionView{}).State() != SessionGone {
		t.Error("a zero token or session view matches")
	}
}

// A sealed value shares nothing with what built it or what it hands out.
func TestSealed_NoAliasing(t *testing.T) {
	scope := int64(5)
	exp := time.Unix(100, 0)
	p := NewPrincipal(3, "a", Agent, false, &scope, exp)
	iv := NewIdentityView(3, "a", Agent, false, &scope, false)
	owner := iv
	cv := NewChannelView(9, "dm/a", ChannelInbox, &scope, &owner, false)
	scope = 99 // the caller's variable changes after construction
	if got, _ := p.ScopeID(); got != 5 {
		t.Errorf("Principal scope = %d after the caller changed its pointee", got)
	}
	if got, _ := iv.ScopeID(); got != 5 {
		t.Errorf("IdentityView scope = %d after the caller changed its pointee", got)
	}
	if got, _ := cv.ScopeID(); got != 5 {
		t.Errorf("ChannelView scope = %d after the caller changed its pointee", got)
	}
	owner = NewIdentityView(4, "b", Human, true, nil, true) // and its owner argument
	got, ok := cv.Owner()
	if !ok || got.ID() != 3 || got.Admin() {
		t.Errorf("ChannelView owner = %+v after the caller replaced its argument", got)
	}
	// Accessors return values, never a pointer or a slice into the value.
	for _, ty := range []reflect.Type{
		reflect.TypeFor[Principal](), reflect.TypeFor[IdentityView](), reflect.TypeFor[ChannelView](), reflect.TypeFor[SessionView](),
		reflect.TypeFor[Settings](), reflect.TypeFor[RegTokenView](), reflect.TypeFor[ServerTokenView](), reflect.TypeFor[Entry](), reflect.TypeFor[Decision](),
	} {
		for m := range ty.Methods() {
			for r := range m.Type.NumOut() {
				switch k := m.Type.Out(r).Kind(); k {
				case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Chan, reflect.Func, reflect.Interface, reflect.UnsafePointer:
					t.Errorf("%s.%s returns a %s: it can alias internal state", ty.Name(), m.Name, k)
				}
			}
		}
	}
}

// The sealed types decode from nothing: a caller could not otherwise be kept
// from building an administrator out of a request body or a row.
func TestSealed_NoDecoding(t *testing.T) {
	banned := []string{"UnmarshalJSON", "UnmarshalText", "UnmarshalBinary", "GobDecode", "Scan", "UnmarshalYAML", "UnmarshalXML"}
	for _, ty := range []reflect.Type{
		reflect.TypeFor[Principal](), reflect.TypeFor[Decision](), reflect.TypeFor[Entry](), reflect.TypeFor[IdentityView](),
		reflect.TypeFor[ChannelView](), reflect.TypeFor[SessionView](), reflect.TypeFor[Settings](), reflect.TypeFor[RegTokenView](),
		reflect.TypeFor[ServerTokenView](), reflect.TypeFor[Facts](),
	} {
		for _, ptr := range []reflect.Type{ty, reflect.PointerTo(ty)} {
			for _, name := range banned {
				if _, ok := ptr.MethodByName(name); ok {
					t.Errorf("%s has %s", ptr, name)
				}
			}
		}
		for f := range ty.Fields() {
			if f.IsExported() {
				t.Errorf("%s has the exported field %s", ty.Name(), f.Name)
			}
		}
	}
}
