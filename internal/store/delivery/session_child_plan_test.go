package delivery_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

type childWork struct{ starts, blocks int64 }

// Every child statement selects by session_id only. A matching range
// elsewhere in the plan cannot excuse an unbounded scan.
func oracleChildWork(plan []storetest.PlanLine, index string, ids int) (childWork, error) {
	var w childWork
	for _, line := range plan {
		if (line.Operation == "TABLE ACCESS" || line.Operation == "INDEX") && strings.Contains(line.Options, "FULL") {
			return childWork{}, fmt.Errorf("unbounded child access: %s %s", line.Operation, line.Options)
		}
		if !strings.EqualFold(line.ObjectName, index) {
			continue
		}
		if line.Operation != "INDEX" || line.Options != "RANGE SCAN" || w.starts != 0 {
			return childWork{}, fmt.Errorf("expected one range scan of %s", index)
		}
		if line.LastStarts < 1 || line.LastStarts > int64(ids) {
			return childWork{}, fmt.Errorf("%s starts=%d for %d distinct ids", index, line.LastStarts, ids)
		}
		if !slices.ContainsFunc(plan, func(p storetest.PlanLine) bool {
			return p.ID == line.ParentID && p.Operation == "INLIST ITERATOR" && p.LastStarts > 0
		}) {
			return childWork{}, fmt.Errorf("%s range missing INLIST ITERATOR", index)
		}
		w = childWork{line.LastStarts, line.LastCRBufferGets}
	}
	if w.starts == 0 {
		return w, fmt.Errorf("no range scan of %s", index)
	}
	return w, nil
}

func TestSession_ChildPlan(t *testing.T) {
	// Oracle can choose a fast full scan at the half-share. The presence
	// of another, bounded index line alone must not make that acceptable.
	in := storetest.PlanLine{ID: 2, Operation: "INLIST ITERATOR", LastStarts: 1}
	scan := storetest.PlanLine{ID: 3, ParentID: 2, Operation: "INDEX", Options: "RANGE SCAN", ObjectName: "BITM_PK", LastStarts: 100, LastCRBufferGets: 147}
	if w, err := oracleChildWork([]storetest.PlanLine{in, scan}, "bitm_pk", 100); err != nil || w.starts != 100 || w.blocks != 147 {
		t.Fatalf("good plan: %+v %v", w, err)
	}
	for name, change := range map[string]func([]storetest.PlanLine){
		"fast full scan":   func(p []storetest.PlanLine) { p[1].Options = "FAST FULL SCAN" },
		"missing iterator": func(p []storetest.PlanLine) { p[0].ID = 4 },
		"wrong index":      func(p []storetest.PlanLine) { p[1].ObjectName = "CURS_PK" },
		"too many starts":  func(p []storetest.PlanLine) { p[1].LastStarts = 101 },
		"unused":           func(p []storetest.PlanLine) { p[1].LastStarts = 0 },
		"second walk":      func(p []storetest.PlanLine) { p[2] = scan },
		"other full index": func(p []storetest.PlanLine) {
			p[2] = storetest.PlanLine{Operation: "INDEX", Options: "FULL SCAN", ObjectName: "BITM_PK"}
		},
		"full table": func(p []storetest.PlanLine) {
			p[2] = storetest.PlanLine{Operation: "TABLE ACCESS", Options: "FULL", ObjectName: "BATCH_ITEMS"}
		},
	} {
		plan := []storetest.PlanLine{in, scan, {}}
		change(plan)
		if _, err := oracleChildWork(plan, "bitm_pk", 100); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
}
