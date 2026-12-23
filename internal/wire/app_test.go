package wire_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/wire"
)

func step(name string, log *[]string, err error) wire.StartStep {
	return wire.StartStep{Name: name, Run: func(context.Context) error {
		*log = append(*log, name)
		return err
	}}
}

// The order is frozen (Foundation 5): shared settings, bootstrap, general,
// inbox backfill, administrator warning.
func TestStepNames_Frozen(t *testing.T) {
	want := []string{"shared settings", "bootstrap", "general", "inbox backfill", "administrator warning"}
	if !slices.Equal(wire.StepNames(), want) {
		t.Errorf("StepNames() = %v, want %v", wire.StepNames(), want)
	}
	// A caller cannot reorder the frozen list through the returned slice.
	wire.StepNames()[0] = "x"
	if wire.StepNames()[0] != "shared settings" {
		t.Error("StepNames() returns the package's own slice")
	}
}

func TestRunSteps_InOrderThenStops(t *testing.T) {
	var ran []string
	all := []wire.StartStep{
		step(wire.StepSharedSettings, &ran, nil), step(wire.StepBootstrap, &ran, nil), step(wire.StepGeneral, &ran, nil),
		step(wire.StepInboxBackfill, &ran, nil), step(wire.StepAdminWarning, &ran, nil),
	}
	if err := wire.RunSteps(t.Context(), all); err != nil || !slices.Equal(ran, wire.StepNames()) {
		t.Errorf("ran %v, %v", ran, err)
	}
	// A subset in order runs; none is fine.
	ran = nil
	if err := wire.RunSteps(t.Context(), []wire.StartStep{all[1], all[3]}); err != nil || !slices.Equal(ran, []string{"bootstrap", "inbox backfill"}) {
		t.Errorf("subset ran %v, %v", ran, err)
	}
	if err := wire.RunSteps(t.Context(), nil); err != nil {
		t.Errorf("no steps: %v", err)
	}
	// A failing step stops the rest and its name is in the error.
	ran = nil
	cause := errors.New("db is on fire")
	failing := []wire.StartStep{all[0], step(wire.StepBootstrap, &ran, cause), all[2]}
	err := wire.RunSteps(t.Context(), failing)
	if err == nil || !strings.Contains(err.Error(), "bootstrap") || !errors.Is(err, cause) {
		t.Errorf("err = %v, want one naming bootstrap and wrapping the cause", err)
	}
	if !slices.Equal(ran, []string{"shared settings", "bootstrap"}) {
		t.Errorf("ran %v, want the steps up to the failing one only", ran)
	}
}

func TestRunSteps_RefusesBadLists(t *testing.T) {
	var ran []string
	a, b := step(wire.StepSharedSettings, &ran, nil), step(wire.StepBootstrap, &ran, nil)
	for name, list := range map[string][]wire.StartStep{
		"out of order": {b, a},
		"twice":        {a, a},
		"unknown":      {{Name: "frobnicate", Run: func(context.Context) error { return nil }}},
		"no run":       {{Name: wire.StepGeneral}},
	} {
		err := wire.RunSteps(t.Context(), list)
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(ran) != 0 {
		t.Errorf("a refused list ran %v: the list is checked before any step", ran)
	}
	if err := wire.RunSteps(t.Context(), []wire.StartStep{{Name: "frobnicate", Run: func(context.Context) error { return nil }}}); err == nil || !strings.Contains(err.Error(), "frobnicate") {
		t.Errorf("err = %v, want one naming frobnicate", err)
	}
}

func TestRunSteps_ContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var ran []string
	first := wire.StartStep{Name: wire.StepSharedSettings, Run: func(context.Context) error { cancel(); ran = append(ran, "a"); return nil }}
	second := step(wire.StepBootstrap, &ran, nil)
	if err := wire.RunSteps(ctx, []wire.StartStep{first, second}); err == nil || !strings.Contains(err.Error(), "bootstrap") {
		t.Errorf("err = %v, want the canceled context named at the next step", err)
	}
	if !slices.Equal(ran, []string{"a"}) {
		t.Errorf("ran %v", ran)
	}
}
