package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const specHead = "openapi: 3.1.0\ninfo: {title: t, version: '1'}\npaths:\n"

func genFrom(t *testing.T, paths string) error {
	t.Helper()
	dir := t.TempDir()
	spec := filepath.Join(dir, "s.yaml")
	if err := os.WriteFile(spec, []byte(specHead+paths), 0o600); err != nil {
		t.Fatal(err)
	}
	return run(spec, filepath.Join(dir, "out.go"))
}

func TestRefusesDuplicateID(t *testing.T) {
	err := genFrom(t, "  /a:\n    get: {operationId: getX, responses: {'200': {description: ok}}}\n  /b:\n    get: {operationId: getX, responses: {'200': {description: ok}}}\n")
	if err == nil || !strings.Contains(err.Error(), `"getX"`) {
		t.Fatalf("err = %v, want a duplicate-id error naming getX", err)
	}
}

func TestRefusesBadID(t *testing.T) {
	err := genFrom(t, "  /a:\n    get: {operationId: Get-X, responses: {'200': {description: ok}}}\n")
	if err == nil || !strings.Contains(err.Error(), `"Get-X"`) {
		t.Fatalf("err = %v, want an error naming Get-X", err)
	}
}
