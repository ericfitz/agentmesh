package bootstrap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/bootstrapfile"
	"github.com/ericfitz/agentmesh/internal/store/locks"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/ports/portstest"
)

// ApplyTxForTest runs applyTx directly inside tx without InTx retries so
// concurrency tests can observe any database deadlock immediately.
func ApplyTxForTest(ctx context.Context, s *Store, tx *sql.Tx, f bootstrapfile.File) (Result, error) {
	var res Result
	if err := s.applyTx(ctx, tx, f, &res); err != nil {
		return Result{}, err
	}
	return res, nil
}

func TestBootstrap_ChannelReadsThroughPort(t *testing.T) {
	t.Run("renamed bound channel is a conflict via LiveName", func(t *testing.T) {
		fake := &portstest.Channels{Name: "ops-renamed"}
		resolved, err := resolveChannelBindings(t.Context(), fake, nil, []channelBinding{
			{EntryName: "ops", ObjectID: 42},
		})
		if err != nil {
			t.Fatalf("resolveChannelBindings: %v", err)
		}
		matched, err := matchChannelBinding("ops", resolved)
		if matched {
			t.Fatal("matched = true, want false on renamed channel")
		}
		var ee *bootstrapfile.EntryError
		if !errors.As(err, &ee) {
			t.Fatalf("err = %T (%v), want *bootstrapfile.EntryError", err, err)
		}
		if ee.Entry != "channels[ops]" || !strings.Contains(ee.Reason, "ops-renamed") {
			t.Fatalf("EntryError = %+v, want entry channels[ops] naming ops-renamed", ee)
		}
	})

	t.Run("updated file entry matches renamed bound channel by id", func(t *testing.T) {
		fake := &portstest.Channels{Name: "ops-renamed"}
		resolved, err := resolveChannelBindings(t.Context(), fake, nil, []channelBinding{
			{EntryName: "ops", ObjectID: 42},
		})
		if err != nil {
			t.Fatalf("resolveChannelBindings: %v", err)
		}
		matched, err := matchChannelBinding("ops-renamed", resolved)
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if !matched {
			t.Fatal("matched = false, want true")
		}
	})

	t.Run("deleted bound channel with stale binding is a conflict", func(t *testing.T) {
		fake := &portstest.Channels{Err: ports.ErrNotFound}
		resolved, err := resolveChannelBindings(t.Context(), fake, nil, []channelBinding{
			{EntryName: "ops", ObjectID: 42},
		})
		if err != nil {
			t.Fatalf("resolveChannelBindings: %v", err)
		}
		matched, err := matchChannelBinding("ops", resolved)
		if matched {
			t.Fatal("matched = true, want false")
		}
		var ee *bootstrapfile.EntryError
		if !errors.As(err, &ee) || ee.Entry != "channels[ops]" {
			t.Fatalf("err = %v, want *bootstrapfile.EntryError for channels[ops]", err)
		}
	})

	t.Run("AST finds no SQL naming channels table and no channels store import", func(t *testing.T) {
		entries, err := os.ReadDir(".")
		if err != nil {
			t.Fatal(err)
		}
		sqlKeyword := regexp.MustCompile(`(?i)\b(SELECT|INSERT|UPDATE|DELETE)\b`)
		channelsWord := regexp.MustCompile(`(?i)\bchannels\b`)
		fset := token.NewFileSet()
		checked := 0
		for _, ent := range entries {
			name := ent.Name()
			if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			checked++
			file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			for _, imp := range file.Imports {
				p, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					t.Fatalf("unquote import %s: %v", imp.Path.Value, err)
				}
				if strings.HasSuffix(p, "/channels") {
					t.Errorf("%s imports %q; bootstrap must use ports.ChannelCreator only", name, p)
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				s, err := strconv.Unquote(lit.Value)
				if err != nil {
					return true
				}
				if sqlKeyword.MatchString(s) && channelsWord.MatchString(s) {
					pos := fset.Position(lit.Pos())
					t.Errorf("%s:%d: SQL string references channels table: %q", pos.Filename, pos.Line, s)
				}
				return true
			})
		}
		if checked == 0 {
			t.Fatal("no production .go files checked in internal/store/bootstrap")
		}
	})
}

func TestIsStoreError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "locks.ErrNoLockRow", err: locks.ErrNoLockRow, want: true},
		{name: "wrapped locks.ErrNoLockRow", err: fmt.Errorf("apply: %w", locks.ErrNoLockRow), want: true},
		{name: "context.Canceled", err: context.Canceled, want: true},
		{name: "context.DeadlineExceeded", err: context.DeadlineExceeded, want: true},
		{name: "non-store error", err: errors.New("conflict"), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isStoreError(nil, tc.err); got != tc.want {
				t.Fatalf("isStoreError(nil, %v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
