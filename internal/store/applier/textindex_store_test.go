//go:build store

package applier_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/applier"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/schema"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// TestCatalog_TextIndex: a text header is held only by a usable text index:
// not by a plain index (Postgres), nor by one whose build failed (Oracle).
// The column such an index covers reads as "words", and the index's own
// tables are left out of the snapshot.
func TestCatalog_TextIndex(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		typ, unusable, usable := "tsvector",
			"CREATE INDEX ti_ix ON ti (words)",
			"CREATE INDEX ti_ix ON ti USING gin (words)"
		if env.Engine == dialect.Oracle {
			typ = "CLOB"
			plain := "CREATE INDEX ti_ix ON ti (words) INDEXTYPE IS CTXSYS.CONTEXT"
			usable = plain + " PARAMETERS ('LEXER agentmesh_lexer WORDLIST agentmesh_words')"
			unusable = plain + " PARAMETERS ('WORDLIST no_such_wordlist')"
		}
		f.ddl("CREATE TABLE ti (words " + typ + " NOT NULL)")
		o := dialect.Object{Index: "ti_ix", Table: "ti", Columns: []string{"words"}, Text: true}
		has := func() bool {
			t.Helper()
			ok, err := f.c.Has(t.Context(), f.x.Owner, dialect.KindIndex, o)
			if err != nil {
				t.Fatalf("Has: %s", f.safe(err))
			}
			return ok
		}
		_, err := f.x.Owner.ExecContext(t.Context(), unusable)
		if env.Engine == dialect.Oracle {
			if err == nil {
				t.Fatal("the index with a missing wordlist was built")
			}
			t.Logf("failed build: %s", f.safe(err))
		} else if err != nil {
			t.Fatalf("plain index: %s", f.safe(err))
		}
		if has() {
			t.Error("Has is true for an index that is no usable text index")
		}
		f.ddl("DROP INDEX ti_ix")
		if env.Engine == dialect.Oracle {
			f.ddl("BEGIN CTX_DDL.CREATE_PREFERENCE('agentmesh_words', 'BASIC_WORDLIST'); END;")
			f.ddl("BEGIN CTX_DDL.SET_ATTRIBUTE('agentmesh_words', 'WILDCARD_MAXTERMS', '0'); END;")
			f.ddl("BEGIN CTX_DDL.CREATE_PREFERENCE('agentmesh_lexer', 'BASIC_LEXER'); END;")
			f.ddl("BEGIN CTX_DDL.SET_ATTRIBUTE('agentmesh_lexer', 'MIXED_CASE', 'NO'); END;")
			// Built, but each without one of the two settings.
			for _, params := range []string{"", " PARAMETERS ('LEXER agentmesh_lexer')", " PARAMETERS ('WORDLIST agentmesh_words')"} {
				f.ddl("CREATE INDEX ti_ix ON ti (words) INDEXTYPE IS CTXSYS.CONTEXT" + params)
				if has() {
					t.Errorf("Has is true for a text index with%q", params)
				}
				f.ddl("DROP INDEX ti_ix")
			}
		}
		f.ddl(usable)
		if !has() {
			t.Error("Has is false for the text index")
		}
		want := dialect.Snapshot{Tables: []dialect.TableInfo{{
			Name:    "ti",
			Columns: []dialect.ColumnInfo{{Name: "words", Type: "words"}},
			Indexes: []dialect.IndexInfo{{Name: "ti_ix", Columns: []string{"words"}, Text: true}},
		}}}
		if got := f.snapshot(); !reflect.DeepEqual(got, want) {
			t.Errorf("snapshot = %+v, want %+v", got, want)
		}
	})
}

// wildcardLimit is the WILDCARD_MAXTERMS the built text index holds.
func (f *fx) wildcardLimit() []string {
	return f.strings("SELECT ixv_value FROM ctx_user_index_values WHERE ixv_index_name = 'SITEM_WORDS_IX' AND ixv_attribute = 'WILDCARD_MAXTERMS'")
}

// TestApplier_TextIndex: a run stopped after the text index and before its
// record resumes, and a second run changes nothing. On Oracle the run starts
// from a leftover preference with the default limit, and the built index
// holds the limit 0.
func TestApplier_TextIndex(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		f := newFx(t, env)
		files := f.load("")
		n := slices.IndexFunc(files[0].Statements, func(s schema.Statement) bool { return s.Object.Index == "sitem_words_ix" }) + 1
		if n == 0 {
			t.Fatal("no statement makes sitem_words_ix")
		}
		if env.Engine == dialect.Oracle {
			if len(f.strings("SELECT pre_name FROM ctx_user_preferences WHERE pre_name = 'AGENTMESH_WORDS'")) > 0 {
				f.ddl("BEGIN CTX_DDL.DROP_PREFERENCE('agentmesh_words'); END;")
			}
			f.ddl("BEGIN CTX_DDL.CREATE_PREFERENCE('agentmesh_words', 'BASIC_WORDLIST'); END;")
		}
		die := func(_ context.Context, p applier.HookPoint, _ dialect.Execer, _ string, i int) error {
			if p == applier.HookAfterExec && i == n {
				return applier.ErrDie
			}
			return nil
		}
		if _, err := f.apply(applier.WithHook(f.opts("dead-run", files), die)); !errors.Is(err, applier.ErrDie) {
			t.Fatalf("Apply = %s, want the death", f.safe(err))
		}
		f.exec("UPDATE schema_lease SET expires_at = "+f.d.NowPlusMillis(f.d.Placeholder(1))+" WHERE id = 1", -1000)
		var rec recorder
		o := f.opts("rescue-run", files)
		o.TakeOver = "dead-run"
		if res, err := f.apply(applier.WithHook(o, rec.hook(nil))); err != nil || res.ToVersion != 1 {
			t.Fatalf("take-over run = %+v, %s; want version 1", res, f.safe(err))
		}
		var tolerated []int // Postgres rolled the index back with its record
		if env.Engine == dialect.Oracle {
			tolerated = []int{n}
		}
		if got := rec.at(applier.HookTolerated); !slices.Equal(got, tolerated) {
			t.Errorf("tolerated = %v, want %v", got, tolerated)
		}
		before := f.snapshot()
		if res := f.mustApply(f.opts("again", files)); res.Statements != 0 {
			t.Errorf("second run = %+v, want no statement", res)
		}
		if got := f.snapshot(); !reflect.DeepEqual(got, before) {
			t.Errorf("the second run changed the schema")
		}
		if env.Engine == dialect.Oracle {
			if got := f.wildcardLimit(); !reflect.DeepEqual(got, []string{"0"}) {
				t.Errorf("the index's WILDCARD_MAXTERMS = %q, want 0", got)
			}
		}
	})
}

// TestApplier_CTXAPPMissing: on Oracle an owner whose session holds no
// CTXAPP is refused, naming the role and the grant, before any table exists.
func TestApplier_CTXAPPMissing(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		if env.Engine != dialect.Oracle {
			t.Skip("Oracle only")
		}
		f := newFx(t, env)
		// Apply takes the session left idle here, and closes it at its end.
		f.x.Owner.SetMaxIdleConns(1)
		t.Cleanup(func() { f.x.Owner.SetMaxIdleConns(0) })
		conn, err := f.x.Owner.Conn(t.Context())
		if err != nil {
			t.Fatal(f.safe(err))
		}
		_, err = conn.ExecContext(t.Context(), "SET ROLE NONE")
		_ = conn.Close()
		if err != nil {
			t.Fatal(f.safe(err))
		}
		_, err = f.apply(f.opts("no-ctxapp", f.load("")))
		if err == nil || !strings.Contains(err.Error(), "GRANT CTXAPP TO "+f.x.Name) {
			t.Fatalf("Apply = %v, want a refusal naming the grant", err)
		}
		f.noTables()
	})
}
