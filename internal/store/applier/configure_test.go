package applier

import (
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/ora"
	"github.com/ericfitz/agentmesh/internal/store/pg"
	"github.com/ericfitz/agentmesh/internal/store/schema"
)

// unitFiles are n files in version order, each with two statements.
func unitFiles(n int) []schema.File {
	var files []schema.File
	for v := 1; v <= n; v++ {
		files = append(files, schema.File{
			Name: "000" + string(rune('0'+v)) + "_f.sql", Version: v, Checksum: "sum" + string(rune('0'+v)),
			Statements: []schema.Statement{{Index: 1, Kind: dialect.KindTable}, {Index: 2, Kind: dialect.KindIndex}},
		})
	}
	return files
}

func unitOptions() Options {
	return Options{Owner: "am_owner", RuntimeRole: "am_role", Holder: "me", Files: unitFiles(2)}
}

func TestConfigure_Refusals(t *testing.T) {
	outOfOrder := unitFiles(2)
	outOfOrder[0], outOfOrder[1] = outOfOrder[1], outOfOrder[0]
	gap := unitFiles(3)
	gap = append(gap[:1], gap[2])
	for _, d := range []dialect.Dialect{pg.Dialect{}, ora.Dialect{}} {
		for _, c := range []struct {
			name   string
			change func(*Options)
			want   string // a part of the refusal; "" when accepted
		}{
			{"defaults", func(*Options) {}, ""},
			{"no files", func(o *Options) { o.Files = nil }, "no schema files"},
			{"files out of order", func(o *Options) { o.Files = outOfOrder }, "want 1"},
			{"a version gap", func(o *Options) { o.Files = gap }, "want 2"},
			{"lease 999ms", func(o *Options) { o.Lease = 999 * time.Millisecond }, "at least 1s"},
			{"lease 1s, lock wait 1s", func(o *Options) { o.Lease, o.LockWait = time.Second, time.Second }, "lock wait plus 15s"},
			{"lock wait + 15s == lease", func(o *Options) { o.Lease, o.LockWait = 20*time.Second, 5*time.Second }, "lock wait plus 15s"},
			{"lock wait + 15s > lease", func(o *Options) { o.Lease, o.LockWait = 20*time.Second, 6*time.Second }, "lock wait plus 15s"},
			{"lock wait + 15s just under lease", func(o *Options) { o.Lease, o.LockWait = 20*time.Second+time.Millisecond, 5*time.Second }, ""},
			{"default lock wait, lease 45s", func(o *Options) { o.Lease = 45 * time.Second }, "lock wait plus 15s"},
			{"default lock wait, lease 46s", func(o *Options) { o.Lease = 46 * time.Second }, ""},
			{"take-over of itself", func(o *Options) { o.TakeOver = o.Holder }, "take-over holder is this run"},
			{"take-over of another", func(o *Options) { o.TakeOver = "other" }, ""},
		} {
			t.Run(string(d.Engine())+"/"+c.name, func(t *testing.T) {
				o := unitOptions()
				c.change(&o)
				r := &run{d: d}
				err := r.configure(o)
				switch {
				case c.want == "" && err != nil:
					t.Errorf("configure = %v, want nil", err)
				case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
					t.Errorf("configure = %v, want a refusal containing %q", err, c.want)
				}
			})
		}
	}
}

func TestCheckState(t *testing.T) {
	files := unitFiles(2)
	done := func(n int, completed bool, sum string) progress {
		return progress{checksum: sum, done: n, completed: completed}
	}
	for _, c := range []struct {
		name    string
		version int
		recs    map[int]progress
		want    string // "" when accepted
	}{
		{"empty", 0, nil, ""},
		{"file 1 half done", 0, map[int]progress{1: done(1, false, "sum1")}, ""},
		{"both done", 2, map[int]progress{1: done(2, true, "sum1"), 2: done(2, true, "sum2")}, ""},
		{"version ahead of the files", 3, nil, "ahead of the files"},
		{"a record of no file", 0, map[int]progress{3: done(1, false, "x")}, "which no file has"},
		{"a record of version 0", 0, map[int]progress{0: done(1, false, "x")}, "which no file has"},
		{"statements_done negative", 0, map[int]progress{1: done(-1, false, "sum1")}, "records -1 of 2"},
		{"statements_done past the file", 0, map[int]progress{1: done(3, false, "sum1")}, "records 3 of 2"},
		{"completed before the last statement", 0, map[int]progress{1: done(1, true, "sum1")}, "records 1 of 2"},
		{"all done but not completed", 0, map[int]progress{1: done(2, false, "sum1")}, "records 2 of 2"},
		{"changed file", 1, map[int]progress{1: done(2, true, "other")}, "changed after it was applied"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := checkState(files, c.version, c.recs)
			switch {
			case c.want == "" && err != nil:
				t.Errorf("checkState = %v, want nil", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("checkState = %v, want an error containing %q", err, c.want)
			}
		})
	}
}
