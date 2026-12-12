//go:build race

package httpserver

// raceFactor scales time budgets under the race detector.
const raceFactor = 10
