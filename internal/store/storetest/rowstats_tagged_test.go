package storetest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"
)

// This id came from the measured session's GV$SESSION on the ADB. Keep
// whitespace, case and bind numbering byte-for-byte.
func TestOracleSQLID(t *testing.T) {
	const q = "SELECT COUNT(*),COUNT(CASE WHEN lease_expires_at<=SYS_EXTRACT_UTC(:1) THEN 1 END),MAX(CASE WHEN resume_hash=:2 THEN lease_expires_at END) FROM sessions WHERE identity_id=:3 AND closed_at IS NULL"
	if got := oracleSQLID(q); got != "65q9c5qqbyat5" {
		t.Errorf("session count SQL ID %q", got)
	}
}

func TestTaggedRowSourceStats(t *testing.T) {
	const statement = "DELETE /*+ INDEX_RS_ASC(batch_items bitm_pk) */ FROM batch_items WHERE session_id=:1"
	for _, problem := range []string{"valid", "probe", "wrong parent", "absent", "sibling", "other child", "invalid", "twice", "wrong schema", "changed"} {
		t.Run(problem, func(t *testing.T) {
			f := newRowStatsFixture(t)
			f.dbc.rows["SELECT 1 FROM dual"] = [][]driver.Value{{int64(1)}}
			f.admin.rows[sqlFrag] = [][]driver.Value{{int64(1), "AMTEST_O", nil, int64(0), "VALID"}}
			probes, measured, exact := 0, 0, 0
			var previous string
			f.dbc.onRecord = func(q string) {
				var mismatch string
				switch {
				case q == "ALTER SESSION SET CURSOR_SHARING = EXACT":
					exact++
					return
				case strings.HasPrefix(q, "SELECT 1 FROM dual /* rs:"):
					probes++
					mismatch = "probe"
				case strings.HasPrefix(q, statement):
					measured++
					if !strings.HasPrefix(q, statement+" /* rs:") || !strings.HasSuffix(q, " */") || q == previous || exact != measured {
						t.Error("statement tag missing, repeated, or cursor sharing not exact")
					}
					previous = q
					mismatch = "wrong parent"
				default:
					return
				}
				id := oracleSQLID(q)
				if problem == mismatch {
					id = "123456789abcd"
				}
				f.admin.rows[sessionFrag] = [][]driver.Value{{int64(1), id, int64(0), nil, "AMTEST_O"}}
			}
			f.admin.onRecord = func(q string) {
				if problem == "changed" && strings.Contains(q, planFrag) {
					f.admin.rows[sqlFrag][0][4] = "INVALID"
				}
			}
			row := f.admin.rows[sqlFrag][0]
			switch problem {
			case "absent":
				f.admin.rows[sqlFrag] = nil
			case "sibling":
				f.admin.rows[sqlFrag] = append(f.admin.rows[sqlFrag], row)
			case "other child":
				row[3] = int64(1)
			case "invalid":
				row[4] = "INVALID"
			case "twice":
				row[0] = int64(2)
			case "wrong schema":
				row[1] = "OTHER"
			}
			run := func() ([]PlanLine, error) {
				return f.env.TaggedRowSourceStats(t.Context(), f.db, statement, func(ctx context.Context, tx *sql.Tx, q string) error {
					_, err := tx.ExecContext(ctx, q, 1)
					return err
				})
			}
			lines, err := run()
			if problem == "valid" {
				if err != nil || len(lines) != 2 {
					t.Fatalf("first measurement: lines=%d, err=%v", len(lines), err)
				}
				lines, err = run()
				if err != nil || len(lines) != 2 || measured != 2 || probes != 1 {
					t.Fatalf("second measurement: lines=%d probes=%d measured=%d err=%v", len(lines), probes, measured, err)
				}
				return
			}
			if err == nil || len(lines) > 0 || strings.Contains(err.Error(), statement) {
				t.Fatal("unverified cursor returned a plan or exposed SQL")
			}
			if (problem == "probe" || problem == "wrong parent") && (!strings.Contains(err.Error(), "123456789abcd") || !strings.Contains(err.Error(), "inst_id=1") || !strings.Contains(err.Error(), "expected=")) {
				t.Error("missing SQL ID mismatch diagnostic")
			}
			if problem == "absent" && !strings.Contains(err.Error(), "0 GV$SQL rows") {
				t.Error("missing cursor diagnostic")
			}
			if measured > 1 || (problem == "probe" && measured != 0) || strings.Join(f.dbc.eventLog(), ",") != "begin,rollback,close" {
				t.Fatalf("measured %d times, events %v", measured, f.dbc.eventLog())
			}
		})
	}
}

func TestTaggedRowSourceStats_InvalidStatement(t *testing.T) {
	f := newRowStatsFixture(t)
	for _, q := range []string{"", "  \t", "SELECT 1 FROM dual; \n", "SELECT 1 FROM dual -- trailing"} {
		_, err := f.env.TaggedRowSourceStats(t.Context(), f.db, q, func(context.Context, *sql.Tx, string) error {
			t.Fatal("ran invalid statement")
			return nil
		})
		if err == nil || f.dbc.dials() != 0 {
			t.Error("invalid statement reached the database")
		}
	}
}
