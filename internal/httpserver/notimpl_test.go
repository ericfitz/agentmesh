package httpserver

import (
	"regexp"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers"
	"github.com/ericfitz/agentmesh/internal/handlers/chat"
	"github.com/ericfitz/agentmesh/internal/handlers/delivery"
	"github.com/ericfitz/agentmesh/internal/handlers/handlerstest"
	"github.com/ericfitz/agentmesh/internal/handlers/identity"
	"github.com/ericfitz/agentmesh/internal/handlers/memories"
	"github.com/ericfitz/agentmesh/internal/handlers/search"
	"github.com/ericfitz/agentmesh/internal/handlers/tasks"
	"github.com/ericfitz/agentmesh/internal/opmeta"
)

// panicAll implements nothing: any handler call panics (a nil embedded
// interface), so a 501 proves the chain answered before any handler ran.
type panicAll struct{ api.StrictServerInterface }

func operations(t *testing.T) []*opmeta.Op {
	t.Helper()
	doc, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	tab, err := opmeta.Load(doc)
	if err != nil {
		t.Fatal(err)
	}
	return tab.All()
}

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

func concretePath(op *opmeta.Op) string { return pathParam.ReplaceAllString(op.Path, "1") }

func TestRule_api_13(t *testing.T) {
	t.Run("input", api13Input)
	t.Run("operation", func(t *testing.T) {
		ts := newTestServer(t, func(d *Deps) { d.Impl = panicAll{} })
		n := 0
		for _, op := range operations(t) {
			if handlerstest.Implemented[op.ID] {
				continue
			}
			n++
			for _, length := range []int64{-1, 9} {
				cr := &countingReader{n: 9} // "xxxxxxxxx": not JSON
				r := ts.NewRequest("", op.Method, concretePath(op), cr)
				r.ContentLength = length
				rec := ts.ServeDirect(r)
				p := recProblem(t, rec, 501, "not_implemented")
				want := "The operation " + opmeta.SnakeName(op.ID) + " is not implemented."
				if p["detail"] != want || p["retryable"] != false {
					t.Errorf("%s: %v", op.ID, p)
				}
				if cr.Count() != 0 {
					t.Errorf("%s (length %d): the chain read %d body bytes", op.ID, length, cr.Count())
				}
			}
		}
		if n != 71-len(handlerstest.Implemented) {
			t.Errorf("checked %d operations", n)
		}
	})
	t.Run("oauth", func(t *testing.T) {
		ts := newTestServer(t)
		rec := ts.ServeDirect(ts.NewRequest("", "POST", "/oauth/token", strings.NewReader("grant_type=client_credentials")))
		p := recProblem(t, rec, 501, "not_implemented")
		if _, ok := p["error"]; ok {
			t.Errorf("an OAuth error body: %v", p)
		}
	})
}

// TestImplementedSet: every operation handlers.Implemented() names answers
// something other than 501 through the production Server.
func TestImplementedSet(t *testing.T) {
	impl, err := handlers.Implemented()
	if err != nil {
		t.Fatal(err)
	}
	srv := handlers.New(identity.Handlers{}, chat.Handlers{}, delivery.Handlers{}, tasks.Handlers{}, memories.Handlers{}, search.Handlers{})
	ts := newTestServer(t, func(d *Deps) { d.Impl = srv; d.Implemented = impl; d.Unsupported = handlers.Unsupported() })
	n := 0
	for _, op := range operations(t) {
		if !impl[op.ID] {
			continue
		}
		n++
		rec := ts.ServeDirect(ts.NewRequest("", op.Method, concretePath(op), nil))
		if rec.Code == 501 {
			t.Errorf("%s answered 501", op.ID)
		}
	}
	if n == 0 {
		t.Error("no implemented operation was checked")
	}
}

func TestRule_api_06(t *testing.T) {
	ts := newTestServer(t)
	rec := ts.ServeDirect(ts.NewRequest("", "GET", "/v1/channels/1/messages", nil))
	p := recProblem(t, rec, 501, "not_implemented")
	if p["detail"] != "The operation get_history is not implemented." {
		t.Errorf("detail %v", p["detail"])
	}
	lines := ts.Log.Lines(t)
	if len(lines) != 1 || lines[0]["operation"] != "get_history" || lines[0]["code"] != "not_implemented" {
		t.Errorf("log %v", lines)
	}
}
