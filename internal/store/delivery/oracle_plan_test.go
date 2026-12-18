package delivery_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// A range scan starts once for each selected channel. Only populated
// channels can return rows. The catch-up fixture also has an empty inbox.
type pageBounds struct {
	starts, minRows, maxRows int
}

// The outer sort sees only the bounded results. A sort below the first
// join, even with a top-N buffer, can consume the entire channel.
func oraclePageBound(plan []storetest.PlanLine, want pageBounds) error {
	byID := make(map[int]storetest.PlanLine, len(plan))
	for _, l := range plan {
		byID[l.ID] = l
	}
	var starts, index, table int64
	for _, l := range plan {
		if l.LastStarts == 0 {
			continue
		}
		switch l.ObjectName {
		case "MSG_PK":
			return errors.New("global message index")
		case "MESSAGES":
			if l.Operation != "TABLE ACCESS" || l.Options != "BY INDEX ROWID" {
				return fmt.Errorf("messages access %s %s", l.Operation, l.Options)
			}
			table += l.LastOutputRows
		case "MSG_CHANNEL_SEQ_IX":
			if strings.Contains(l.Options, "MIN/MAX") {
				continue
			} // first message above the mark
			if l.Operation != "INDEX" || !strings.HasPrefix(l.Options, "RANGE SCAN") {
				return fmt.Errorf("unexpected channel index access %s", l.Options)
			}
			// Output counts alone also match a scan that starts at the
			// first key and discards the prefix with a filter. Check the
			// seek itself. Never log the plan's predicate text.
			access := strings.ReplaceAll(l.AccessPredicates, " ", "")
			filter := strings.ReplaceAll(l.FilterPredicates, " ", "")
			if !strings.Contains(access, `"CHANNEL_ID"=`) || !strings.Contains(access, `"SEQ">`) || strings.Contains(filter, `"SEQ">`) {
				return errors.New("channel and lower seq bound must drive index access without a seq filter")
			}
			stop := false
			for p, ok := byID[l.ParentID]; ok; p, ok = byID[p.ParentID] {
				if p.Operation == "NESTED LOOPS" {
					break
				}
				switch p.Operation + " " + p.Options {
				case "COUNT STOPKEY", "WINDOW NOSORT STOPKEY":
					stop = true
				default:
					if strings.HasPrefix(p.Options, "ORDER BY") || p.Operation == "WINDOW" || strings.Contains(p.Operation, "JOIN") {
						return fmt.Errorf("unbounded path through %s %s", p.Operation, p.Options)
					}
				}
			}
			if !stop {
				return errors.New("no stop key over the channel index")
			}
			starts += l.LastStarts
			index += l.LastOutputRows
		default:
			continue
		}
	}
	if starts != int64(want.starts) {
		return fmt.Errorf("channel index started %d times, want %d", starts, want.starts)
	}
	if index < int64(want.minRows) || index > int64(want.maxRows) || table < int64(want.minRows) || table > int64(want.maxRows) {
		return fmt.Errorf("index rows %d, table rows %d, want %d to %d each", index, table, want.minRows, want.maxRows)
	}
	return nil
}

func TestOraclePageBound(t *testing.T) {
	for _, tc := range []struct {
		name               string
		starts, keys, rows int64
		pass               bool
	}{
		{"one live and empty inbox", 2, 10, 10, true},
		{"lookahead", 2, 11, 11, true},
		{"missing inbox", 1, 10, 10, false},
		{"doubled starts", 4, 10, 10, false},
		{"double rows", 2, 20, 20, false},
		{"overscanned index", 2, 20, 10, false},
		{"overscanned table", 2, 10, 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := examplePagePlan()
			plan[3].LastStarts, plan[3].LastOutputRows, plan[2].LastOutputRows = tc.starts, tc.keys, tc.rows
			if (oraclePageBound(plan, pageBounds{starts: 2, minRows: 10, maxRows: 11}) == nil) != tc.pass {
				t.Error("bound disagrees with expected verdict")
			}
		})
	}
}

func examplePagePlan() []storetest.PlanLine {
	return []storetest.PlanLine{
		{ID: 0, ParentID: -1, Operation: "NESTED LOOPS", LastStarts: 1},
		{ID: 1, ParentID: 0, Operation: "WINDOW", Options: "NOSORT STOPKEY", LastStarts: 2},
		{ID: 2, ParentID: 1, Operation: "TABLE ACCESS", Options: "BY INDEX ROWID", ObjectName: "MESSAGES", LastStarts: 2, LastOutputRows: 10},
		{ID: 3, ParentID: 2, Operation: "INDEX", Options: "RANGE SCAN", ObjectName: "MSG_CHANNEL_SEQ_IX", LastStarts: 2, LastOutputRows: 10, AccessPredicates: `"M"."CHANNEL_ID"=:1 AND "M"."SEQ">:2 AND "M"."SEQ"<=:3`},
	}
}

func TestOraclePageBound_PlanShape(t *testing.T) {
	want := pageBounds{starts: 2, minRows: 10, maxRows: 10}
	if err := oraclePageBound(examplePagePlan(), want); err != nil {
		t.Fatal(err)
	}
	t.Run("split scans", func(t *testing.T) {
		p := examplePagePlan()
		p[3].LastOutputRows = 5
		second := p[3]
		second.ID = 4
		if oraclePageBound(append(p, second), want) == nil {
			t.Error("counted only one of two range scans")
		}
	})
	t.Run("sort stopkey", func(t *testing.T) {
		p := examplePagePlan()
		p[1].Operation, p[1].Options = "SORT", "ORDER BY STOPKEY"
		if oraclePageBound(p, want) == nil {
			t.Error("accepted sort below the first join")
		}
	})
	t.Run("full scan", func(t *testing.T) {
		p := examplePagePlan()
		p[2].Options = "FULL"
		if oraclePageBound(p, want) == nil {
			t.Error("accepted full table scan")
		}
	})
	t.Run("filter after access", func(t *testing.T) {
		p := examplePagePlan()
		p[3].FilterPredicates = `"M"."SEQ">:2`
		if oraclePageBound(p, want) == nil {
			t.Error("accepted a lower bound repeated as a filter")
		}
	})
	t.Run("channel filter only", func(t *testing.T) {
		p := examplePagePlan()
		p[3].AccessPredicates = `"M"."SEQ">:2 AND "M"."SEQ"<=:3`
		p[3].FilterPredicates = `"M"."CHANNEL_ID"=:1`
		if oraclePageBound(p, want) == nil {
			t.Error("accepted a channel comparison outside index access")
		}
	})
	t.Run("filter only", func(t *testing.T) {
		p := examplePagePlan()
		p[3].AccessPredicates = `"M"."CHANNEL_ID"=:1 AND "M"."SEQ"<=:3`
		p[3].FilterPredicates = `"M"."SEQ">:2`
		if oraclePageBound(p, want) == nil {
			t.Error("accepted lower bound applied after reading index entries")
		}
	})
}
