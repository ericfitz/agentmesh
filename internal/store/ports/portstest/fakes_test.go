package portstest_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/ports/portstest"
)

func TestIdem_RecordsAndReplays(t *testing.T) {
	f := &portstest.Idem{Replay: true, Result: ports.IdemResult{Status: 201, ID: 5}}
	authorized := false
	res, replayed, err := f.Run(context.Background(), ports.IdemRequest{Key: "k"},
		func(context.Context) error { authorized = true; return nil },
		func(context.Context, *sql.Tx) (ports.IdemResult, error) {
			t.Error("do ran on a replay")
			return ports.IdemResult{}, nil
		})
	if err != nil || !replayed || !authorized || res.ID != 5 || len(f.Requests) != 1 {
		t.Fatalf("res %+v replayed %v authorized %v err %v requests %d", res, replayed, authorized, err, len(f.Requests))
	}
}
