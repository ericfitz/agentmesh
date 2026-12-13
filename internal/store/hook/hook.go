//go:build !store && !apitest

// Package hook marks the points in store code where a test may hold one
// goroutine to force two transactions to overlap. In the server binary Reach
// does nothing and Pause does not exist: the test half is built only with the
// store or apitest tag.
package hook

import "context"

// Reach marks a named point. It does nothing in the server binary.
func Reach(ctx context.Context, point string) {}
