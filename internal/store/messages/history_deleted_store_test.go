//go:build store

package messages_test

import (
	"testing"

	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// A task message whose revision row is gone, as a delete leaves it or a reader
// that races one sees it, reads as deleted among the others.
func TestHistory_DeletedTask(t *testing.T) {
	storetest.EachEngine(t, func(t *testing.T, env *storetest.Env) {
		a := fixture.NewAgent(t, env)
		ch := fixture.NewCleanedTaskList(t, env, a)
		sender := view(t, env, a)
		var ids []int64
		for range 3 {
			id := head(t, env, ch, nil)
			_, err := writeTask(t.Context(), env, sender, nil, messages.TaskRevision{
				TaskID: id, ChannelID: ch, Revision: 1, Subject: "s", Status: "pending", Rank: "a",
			})
			check(t, err)
			ids = append(ids, id)
		}
		ownerExec(t, env, "DELETE FROM task_revisions WHERE task_id = "+env.DB.Dialect().Placeholder(1), ids[0]) //nolint:gosec // dialect placeholder only

		items := history(t, env, messages.HistoryQuery{ChannelID: ch, After: p64(0)}).Items
		if len(items) != 3 {
			t.Fatalf("%d messages, want 3", len(items))
		}
		// Newest first, History reorders what it read.
		newest := history(t, env, messages.HistoryQuery{ChannelID: ch}).Items
		if d := newest[2].Deleted; d == nil || d.TaskID != ids[0] {
			t.Errorf("newest first, the deleted message = %+v", newest[2])
		}
		for i, m := range items {
			if i == 0 {
				if m.Task != nil || m.Deleted == nil || *m.Deleted != (messages.TaskKey{TaskID: ids[i], Revision: 1}) {
					t.Errorf("the deleted message = %+v", m)
				}
			} else if m.Task == nil || m.Task.TaskID != ids[i] || m.Deleted != nil {
				t.Errorf("message %d = %+v", i, m)
			}
		}
	})
}
