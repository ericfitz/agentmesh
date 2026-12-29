package dialect

import (
	"errors"
	"testing"
)

func TestHasIn(t *testing.T) {
	s := Snapshot{Tables: []TableInfo{{
		Name:        "t",
		Columns:     []ColumnInfo{{Name: "a", Type: "id"}, {Name: "b", Type: "string(8)", Nullable: true}},
		Indexes:     []IndexInfo{{Name: "t_b_ix", Columns: []string{"b"}}},
		Constraints: []ConstraintInfo{{Name: "t_fk", Kind: ForeignKey, Columns: []string{"b"}, RefTable: "u", RefColumns: []string{"c"}}},
	}}}
	checks := Checks{"t": {
		{Name: "t_ck", Kind: Check, Columns: []string{"b"}},
		{Name: "t_ab_ck", Kind: Check, Columns: []string{"a", "b"}},
	}}
	cases := []struct {
		k    Kind
		o    Object
		want bool
	}{
		{KindTable, Object{Table: "t", Columns: []string{"a", "b"}}, true},
		{KindTable, Object{Table: "t", Columns: []string{"a"}}, false},
		{KindColumn, Object{Table: "t", Column: "b", Type: "string(8)"}, true},
		{KindColumn, Object{Table: "t", Column: "b", Type: "string(9)"}, false},
		{KindColumn, Object{Table: "x", Column: "b", Type: "string(8)"}, false},
		{KindNull, Object{Table: "t", Column: "b"}, true},
		{KindNotNull, Object{Table: "t", Column: "b"}, false},
		{KindNotNull, Object{Table: "t", Column: "a"}, true},
		{KindNull, Object{Table: "t", Column: "z"}, false},
		{KindIndex, Object{Index: "t_b_ix", Table: "t", Columns: []string{"b"}}, true},
		{KindIndex, Object{Index: "t_b_ix", Table: "t", Columns: []string{"b"}, Unique: true}, false},
		{KindConstraint, Object{Table: "t", Constraint: "t_fk", ConstraintKind: ForeignKey, Columns: []string{"b"}, RefTable: "u", RefColumns: []string{"c"}}, true},
		{KindConstraint, Object{Table: "t", Constraint: "t_fk", ConstraintKind: ForeignKey, Columns: []string{"b"}, RefTable: "u", RefColumns: []string{"d"}}, false},
		{KindConstraint, Object{Table: "t", Constraint: "t_fk", ConstraintKind: UniqueKey, Columns: []string{"b"}}, false},
		{KindConstraint, Object{Table: "t", Constraint: "t_ck", ConstraintKind: Check, Columns: []string{"b"}}, true},
		{KindConstraint, Object{Table: "t", Constraint: "t_ab_ck", ConstraintKind: Check, Columns: []string{"b", "a"}}, true},
		{KindDropTable, Object{Table: "t"}, false},
		{KindDropTable, Object{Table: "x"}, true},
		{KindDropColumn, Object{Table: "t", Column: "a"}, false},
		{KindDropColumn, Object{Table: "t", Column: "z"}, true},
		{KindDropConstraint, Object{Table: "t", Constraint: "t_ck"}, false},
		{KindDropConstraint, Object{Table: "t", Constraint: "t_zz"}, true},
		{KindDropIndex, Object{Table: "t", Index: "t_b_ix"}, false},
		{KindDropIndex, Object{Table: "t", Index: "t_zz_ix"}, true},
		{KindDropIndex, Object{Table: "x", Index: "t_b_ix"}, true},
	}
	for _, c := range cases {
		got, err := HasIn(s, checks, c.k, c.o)
		if err != nil || got != c.want {
			t.Errorf("HasIn(%s, %+v) = %v, %v; want %v", c.k, c.o, got, err, c.want)
		}
	}
	for _, k := range []Kind{KindSeed, KindGrant} {
		if _, err := HasIn(s, checks, k, Object{}); !errors.Is(err, ErrNoObject) {
			t.Errorf("%s: %v, want ErrNoObject", k, err)
		}
	}
	if _, err := HasIn(s, checks, "frob", Object{Table: "t"}); err == nil {
		t.Error("an unknown kind was answered")
	}
	if len(Kinds) != 12 {
		t.Errorf("%d kinds, want 12", len(Kinds))
	}
}
