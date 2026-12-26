//go:build apitest

package tasks

import (
	"bytes"
	"slices"
	"strconv"
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/fixture"
)

func TestRule_task_35_Api(t *testing.T) {
	in, a, list := setup(t)
	blocker := id(create(t, in, a, list, obj{"subject": "blocker", "priority": 2}))
	blocked := id(create(t, in, a, list, obj{"subject": "blocked", "priority": 0}))
	parent := id(create(t, in, a, list, obj{"subject": "parent"}))
	sub := id(create(t, in, a, list, obj{"subject": "sub", "parent": parent}))
	owned := id(create(t, in, a, list, obj{"subject": "owned", "owner": a.ID}))
	// No write stores a reference yet.
	p := in.Env.DB.Dialect().Placeholder
	_, err := in.Env.Owner.ExecContext(t.Context(), "INSERT INTO task_revision_refs (task_id, revision, ordinal, ref_type, target_id) VALUES ("+ //nolint:gosec // dialect placeholders only
		p(1)+", 1, 1, 'blocked_by', "+p(2)+")", blocked, blocker)
	if err != nil {
		t.Fatal(err)
	}

	ready := items(get(t, in, a, tasksURL(list)+"?ready=true"))
	if !slices.Equal(ids(ready), []int64{blocker, sub}) {
		t.Errorf("ready %v, want %d and %d", ids(ready), blocker, sub)
	}
	mine := items(get(t, in, a, tasksURL(list)+"?ready=true&owner="+strconv.FormatInt(a.ID, 10)))
	if !slices.Equal(ids(mine), []int64{owned}) {
		t.Errorf("ready of the owner %v, want %d", ids(mine), owned)
	}
	if got := get(t, in, a, taskURL(list, blocked)); got["blocked"] != true || got["ready"] != false {
		t.Errorf("blocked task %v", got)
	}

	for _, query := range []string{"?owner=1", "?ready=false&owner=1"} {
		refused(t, in, a, 400, "validation", "owner", "GET", tasksURL(list)+query, nil)
	}
	foreign := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, in.Env.Unique("ready"))))
	var first []byte
	for _, owner := range []int64{absent, foreign.ID} {
		status, raw := in.Do(t, "GET", tasksURL(list)+"?ready=true&owner="+strconv.FormatInt(owner, 10), &a, nil)
		if first == nil {
			first = raw
		}
		if status != 200 || !bytes.Equal(raw, first) || string(bytes.TrimSpace(raw)) != `{"items":[]}` {
			t.Errorf("owner %d: HTTP %d %s", owner, status, raw)
		}
	}
	refused(t, in, a, 501, "not_implemented", "", "GET", tasksURL(list)+"?include_deferred=true", nil)
}
