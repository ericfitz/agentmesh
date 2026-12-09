package pg

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

func TestNow_Form(t *testing.T) {
	if got := (Dialect{}).Now(); got != "(SELECT clock_timestamp())" {
		t.Errorf("Now = %q", got)
	}
}

func TestForUpdate_RefusesNonPositiveWait(t *testing.T) {
	for _, w := range []time.Duration{0, -time.Second, 24*time.Hour + 1, math.MaxInt64} {
		s, x, r, err := (Dialect{}).ForUpdate(w)
		if !errors.Is(err, dialect.ErrBadWait) || s != "" || x != "" || r != "" {
			t.Errorf("ForUpdate(%v) = %q %q %q %v", w, s, x, r, err)
		}
	}
	for _, c := range []struct {
		w    time.Duration
		want string
	}{
		{300 * time.Millisecond, "SET LOCAL lock_timeout = '300ms'"},
		{time.Microsecond, "SET LOCAL lock_timeout = '1ms'"},
		{1500*time.Millisecond + time.Microsecond, "SET LOCAL lock_timeout = '1501ms'"},
		{24 * time.Hour, "SET LOCAL lock_timeout = '86400000ms'"},
	} {
		s, x, r, err := (Dialect{}).ForUpdate(c.w)
		if err != nil || s != c.want || x != " FOR UPDATE" || r != "SET LOCAL lock_timeout = DEFAULT" {
			t.Errorf("ForUpdate(%v) = %q %q %q %v", c.w, s, x, r, err)
		}
	}
}

func TestDialect_Text(t *testing.T) {
	d := Dialect{}
	for _, c := range []struct{ got, want string }{
		{d.NowPlusMillis("$2"), "(SELECT clock_timestamp()) + $2::double precision * interval '1 millisecond'"},
		{d.Limit("$3"), " LIMIT $3"},
		{d.KeysetAfter("n", "id", "$1", "$2", "$3"), "n >= $1 AND (n > $2 OR id > $3)"},
		{d.Upsert("probe", []string{"name"}, []string{"n", "flag"}),
			"INSERT INTO probe (name, n, flag) VALUES ($1, $2, $3) ON CONFLICT (name) DO UPDATE SET n = EXCLUDED.n, flag = EXCLUDED.flag"},
		{d.Upsert("probe", []string{"name"}, nil), "INSERT INTO probe (name) VALUES ($1) ON CONFLICT (name) DO NOTHING"},
	} {
		if c.got != c.want {
			t.Errorf("got  %q\nwant %q", c.got, c.want)
		}
	}
	if d.Bool(true) != true || d.Bool(false) != false {
		t.Error("Bool")
	}
}

func TestUpsert_RefusesBadNames(t *testing.T) {
	for _, c := range []struct {
		table      string
		keys, sets []string
	}{
		{"probe; drop", []string{"name"}, nil},
		{"probe", []string{"Name"}, nil},
		{"probe", []string{"name"}, []string{"n = 1"}},
		{"probe", nil, []string{"n"}},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("Upsert(%q, %q, %q) did not panic", c.table, c.keys, c.sets)
				}
			}()
			_ = Dialect{}.Upsert(c.table, c.keys, c.sets)
		}()
	}
}

func TestDialect_RefusesBadText(t *testing.T) {
	d := Dialect{}
	for name, f := range map[string]func(){
		"Limit :1":                func() { d.Limit(":1") },
		"Limit injected":          func() { d.Limit("$1; DROP") },
		"NowPlusMillis literal":   func() { d.NowPlusMillis("1500") },
		"KeysetAfter column":      func() { d.KeysetAfter("n) OR (1=1", "id", "$1", "$2", "$3") },
		"KeysetAfter placeholder": func() { d.KeysetAfter("n", "id", "$1", "$0", "$3") },
		"KeysetAfter reused":      func() { d.KeysetAfter("n", "id", "$1", "$1", "$2") },
		"KeysetAfter p1a == p2":   func() { d.KeysetAfter("n", "id", "$1", "$2", "$1") },
		"KeysetAfter p1b == p2":   func() { d.KeysetAfter("n", "id", "$1", "$2", "$2") },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s did not panic", name)
				}
			}()
			f()
		}()
	}
}
