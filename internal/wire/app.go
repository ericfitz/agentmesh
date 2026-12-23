// Package wire is the one composition of stores, seams, handlers and start
// steps. This file holds what needs no store: the start-step type and the
// App the server runs. wire.go (Base, Build and the per-stream files) lands
// with Foundation 4's stores.
package wire

import (
	"context"
	"fmt"
	"slices"

	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/middleware"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

// StartStep is one step of the start, run after store.CheckStartup and before
// the listener opens. An error fails the start with the step's Name.
type StartStep struct {
	Name string
	Run  func(ctx context.Context) error
}

// App is what the server runs.
type App struct {
	Server      handlers.Server
	Implemented map[string]bool
	Unsupported []opmeta.Input
	Auth        middleware.Authenticator
	Steps       []StartStep               // run in order after store.CheckStartup and before the listener opens
	Stop        func(ctx context.Context) // ends held watches; called when the drain begins
	Settings    kit.Settings              // what the handlers read, the issuer included
}

// The start steps' names, in their frozen order.
const (
	StepSharedSettings = "shared settings"       // Task C.2
	StepBootstrap      = "bootstrap"             // Task A.12
	StepGeneral        = "general"               // Task B.2
	StepInboxBackfill  = "inbox backfill"        // Task B.2
	StepAdminWarning   = "administrator warning" // Task A.12
)

var stepOrder = []string{StepSharedSettings, StepBootstrap, StepGeneral, StepInboxBackfill, StepAdminWarning}

// StepNames returns the frozen order of the start steps.
func StepNames() []string { return slices.Clone(stepOrder) }

// checkSteps refuses a list with an unknown name, a repeated one, a step out
// of the frozen order or a step with no Run.
func checkSteps(steps []StartStep) error {
	last := -1
	for _, s := range steps {
		i := slices.Index(stepOrder, s.Name)
		switch {
		case i < 0:
			return fmt.Errorf("wire: unknown start step %q", s.Name)
		case i == last:
			return fmt.Errorf("wire: start step %q is listed twice", s.Name)
		case i < last:
			return fmt.Errorf("wire: start step %q is out of order (frozen order: %v)", s.Name, stepOrder)
		case s.Run == nil:
			return fmt.Errorf("wire: start step %q has no Run", s.Name)
		}
		last = i
	}
	return nil
}

// RunSteps checks the list, then runs the steps in order and stops at the
// first failure; the error names the step and wraps its cause. A step does
// not run once ctx has ended.
func RunSteps(ctx context.Context, steps []StartStep) error {
	if err := checkSteps(steps); err != nil {
		return err
	}
	for _, s := range steps {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("start step %s: %w", s.Name, err)
		}
		if err := s.Run(ctx); err != nil {
			return fmt.Errorf("start step %s: %w", s.Name, err)
		}
	}
	return nil
}
