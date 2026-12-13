// Command catalogparity is make check-parity's comparison: it reads the
// applied-catalog snapshots the two halves of the gate wrote and fails when one
// is missing, was taken on another tree than the one being gated, or the two
// differ. It opens no database.
//
//	go run ./tools/catalogparity <postgres output dir> <oracle output dir>
//
// The facts of the tree being gated come from CHECK_HEAD, CHECK_MERGE_BASE,
// CHECK_TREE and CHECK_STATE, which make exports.
package main

import (
	"fmt"
	"os"

	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

func main() {
	if err := run(os.Args[1:], os.Getenv); err != nil {
		fmt.Fprintln(os.Stderr, "catalogparity:", err)
		os.Exit(1)
	}
	fmt.Println("catalogparity: the Postgres and Oracle catalogs are equal")
}

func run(args []string, getenv func(string) string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: catalogparity <postgres output dir> <oracle output dir> (got %d arguments)", len(args))
	}
	now := storetest.FactsFromEnv(getenv)
	if now.Tree == "dirty" {
		fmt.Fprintln(os.Stderr, "catalogparity: the tree is dirty: a pass proves only the working state of this tree, not a commit")
	}
	return storetest.CompareCatalogDirs(args[0], args[1], now)
}
