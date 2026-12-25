package tasks

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/messages"
)

var clock = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

// refused fails the test unless err is the Refusal of member and word.
func refused(t *testing.T, err error, member, word string) {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) || r.Member != member || (member == "" && r.Word != word) {
		t.Errorf("err = %v, want a refusal of %q %q", err, member, word)
	}
}

// fixtureTree is tasks 1 to 3 at the top level in that order, and the chain
// 4 to 10 below 1, so 10 is at depth 8. 11 is below 2.
func fixtureTree() *Tree {
	nodes := []Node{{ID: 1, Rank: "b"}, {ID: 2, Rank: "d"}, {ID: 3, Rank: "f"}, {ID: 11, Parent: 2, Rank: "a"}}
	for id := int64(4); id <= 10; id++ {
		parent := id - 1
		if id == 4 {
			parent = 1
		}
		nodes = append(nodes, Node{ID: id, Parent: parent, Rank: "a"})
	}
	return NewTree(nodes)
}

func task(id int64, status string) messages.TaskRevision {
	r := messages.TaskRevision{TaskID: id, Revision: 1, Subject: "s", Status: status, Rank: "d"}
	if status == "in_progress" {
		r.OwnerID = ptr[int64](7)
	}
	return r
}

var comment = messages.TaskRevision{TaskID: 99, Revision: 1, Comment: true, Subject: "c", ParentID: ptr[int64](1)}

func TestRule_task_10(t *testing.T) {
	statuses := []string{"pending", "in_progress", "completed", "rejected"}
	allowed := map[[2]string]bool{
		{"pending", "in_progress"}: true, {"pending", "completed"}: true, {"pending", "rejected"}: true,
		{"in_progress", "pending"}: true, {"in_progress", "completed"}: true, {"in_progress", "rejected"}: true,
		{"completed", "pending"}: true, {"rejected", "pending"}: true,
	}
	for _, from := range statuses {
		for _, to := range statuses {
			p := Patch{Status: ptr(to)}
			if to == "in_progress" {
				p.Owner = ptr[int64](7)
			}
			next, changed, err := update(fixtureTree(), task(2, from), p, clock)
			switch {
			case from == to:
				if err != nil || (changed && to != "in_progress") {
					t.Errorf("%s to %s: changed %v, %v", from, to, changed, err)
				}
			case allowed[[2]string{from, to}]:
				if err != nil || !changed || next.Status != to {
					t.Errorf("%s to %s: %+v, %v", from, to, next, err)
				}
			default:
				refused(t, err, "", "transition")
			}
		}
	}
}

func TestRules_Refusals(t *testing.T) {
	tree := fixtureTree()
	create := func(n NewTask) func() error {
		return func() error { _, err := newTask(tree, n); return err }
	}
	change := func(cur messages.TaskRevision, p Patch) func() error {
		return func() error { _, _, err := update(tree, cur, p, clock); return err }
	}
	claimed := func(cur messages.TaskRevision, until *time.Time) func() error {
		return func() error { _, err := claim(cur, 7, until, clock); return err }
	}
	released := func(cur messages.TaskRevision) func() error {
		return func() error { _, err := release(cur); return err }
	}
	owned := task(2, "pending")
	owned.OwnerID = ptr[int64](8)
	many := map[string]string{}
	manyPatch := map[string]*string{}
	for r := range 33 {
		many[string(rune('A'+r))] = "v"
		manyPatch[string(rune('A'+r))] = ptr("v")
	}
	later, past := clock.Add(time.Hour), clock.Add(-time.Second)
	full := NewTree([]Node{{ID: 1, Rank: "a"}, {ID: 2, Rank: "a0"}, {ID: 3, Rank: "c"}})

	for _, c := range []struct {
		name         string
		run          func() error
		member, word string
	}{
		{"claim a comment", claimed(comment, nil), "", "comment"},
		{"claim in progress", claimed(task(2, "in_progress"), nil), "", "not_pending"},
		{"claim completed", claimed(task(2, "completed"), nil), "", "not_pending"},
		{"claim owned", claimed(owned, nil), "", "owned"},
		{"claim with a past lease", claimed(task(2, "pending"), &past), "leased_until", ""},
		{"claim with a lease of now", claimed(task(2, "pending"), &clock), "leased_until", ""},
		{"release pending", released(task(2, "pending")), "", "not_in_progress"},
		{"release a comment", released(comment), "", "not_in_progress"},
		{"remove status", change(task(2, "pending"), Patch{Remove: []string{"status"}}), "status", ""},
		{"remove subject", change(task(2, "pending"), Patch{Remove: []string{"subject"}}), "subject", ""},
		{"in progress without owner", change(task(2, "pending"), Patch{Status: ptr("in_progress")}), "owner", ""},
		{"owner removed in progress", change(task(2, "in_progress"), Patch{Remove: []string{"owner"}}), "owner", ""},
		{"past lease", change(task(2, "in_progress"), Patch{LeasedUntil: &past}), "leased_until", ""},
		{"lease on pending", change(task(2, "pending"), Patch{LeasedUntil: &later}), "leased_until", ""},
		{"priority 5", change(task(2, "pending"), Patch{Priority: ptr(5)}), "priority", ""},
		{"priority -1", create(NewTask{Priority: ptr(-1)}), "priority", ""},
		{"create under an unknown parent", create(NewTask{Parent: ptr[int64](99)}), "parent", ""},
		{"create at depth 9", create(NewTask{Parent: ptr[int64](10)}), "parent", ""},
		{"update under itself", change(task(2, "pending"), Patch{Parent: ptr[int64](2)}), "parent", ""},
		{"update under its subtask", change(task(2, "pending"), Patch{Parent: ptr[int64](11)}), "parent", ""},
		{"update under an unknown parent", change(task(2, "pending"), Patch{Parent: ptr[int64](99)}), "parent", ""},
		{"subtree to depth 9", change(task(2, "pending"), Patch{Parent: ptr[int64](9)}), "parent", ""},
		{"comment without parent", create(NewTask{Comment: true}), "parent", ""},
		{"comment on an unknown task", create(NewTask{Comment: true, Parent: ptr[int64](99)}), "parent", ""},
		{"comment with owner", create(NewTask{Comment: true, Parent: ptr[int64](1), Owner: ptr[int64](7)}), "owner", ""},
		{"comment with priority", create(NewTask{Comment: true, Parent: ptr[int64](1), Priority: ptr(1)}), "priority", ""},
		{"comment with before", create(NewTask{Comment: true, Parent: ptr[int64](1), Before: ptr[int64](4)}), "before", ""},
		{"comment with after", create(NewTask{Comment: true, Parent: ptr[int64](1), After: ptr[int64](4)}), "after", ""},
		{"comment status", change(comment, Patch{Status: ptr("completed")}), "status", ""},
		{"comment owner", change(comment, Patch{Owner: ptr[int64](7)}), "owner", ""},
		{"comment parent", change(comment, Patch{Parent: ptr[int64](2)}), "parent", ""},
		{"comment parent removed", change(comment, Patch{Remove: []string{"parent"}}), "parent", ""},
		{"comment before", change(comment, Patch{Before: ptr[int64](2)}), "before", ""},
		{"comment after", change(comment, Patch{After: ptr[int64](2)}), "after", ""},
		{"comment priority", change(comment, Patch{Priority: ptr(1)}), "priority", ""},
		{"comment lease", change(comment, Patch{LeasedUntil: &later}), "leased_until", ""},
		{"before a non-sibling", create(NewTask{Before: ptr[int64](11)}), "before", ""},
		{"after a non-sibling", change(task(2, "pending"), Patch{After: ptr[int64](11)}), "after", ""},
		{"before itself", change(task(2, "pending"), Patch{Before: ptr[int64](2)}), "before", ""},
		{"before and after", create(NewTask{Before: ptr[int64](1), After: ptr[int64](2)}), "after", ""},
		{"no rank left", func() error { _, err := newTask(full, NewTask{After: ptr[int64](1)}); return err }, "", "no_rank"},
		{"33 metadata entries", create(NewTask{Metadata: many}), "metadata", ""},
		{"33 metadata entries by update", change(task(2, "pending"), Patch{Metadata: manyPatch}), "metadata", ""},
	} {
		t.Run(c.name, func(t *testing.T) { refused(t, c.run(), c.member, c.word) })
	}
}

func TestRules_Next(t *testing.T) {
	tree := fixtureTree()
	later := clock.Add(time.Hour)
	mark := func(r messages.TaskRevision) messages.TaskRevision {
		r.ReclaimedFrom, r.ReclaimedAt = ptr[int64](5), &clock
		return r
	}
	full := task(2, "in_progress")
	full.Description, full.Priority, full.LeasedUntil = "d", ptr(1), &later
	full.Metadata = map[string]string{"a": "1", "b": "2"}

	next, err := newTask(tree, NewTask{Subject: "s"})
	if err != nil || next.Status != "pending" || next.Rank <= "f" || next.ParentID != nil {
		t.Errorf("newTask = %+v, %v", next, err)
	}
	next, err = newTask(tree, NewTask{Subject: "s", Before: ptr[int64](2)})
	if err != nil || next.Rank <= "b" || next.Rank >= "d" {
		t.Errorf("before 2: rank %q, %v", next.Rank, err)
	}
	next, err = newTask(tree, NewTask{Subject: "c", Comment: true, Parent: ptr[int64](10)})
	if err != nil || next.Status != "" || next.Rank != "" {
		t.Errorf("comment at the deepest task = %+v, %v", next, err)
	}

	next, err = claim(mark(task(2, "pending")), 7, &later, clock)
	if err != nil || next.Status != "in_progress" || *next.OwnerID != 7 || !next.LeasedUntil.Equal(later) || next.ReclaimedFrom != nil || next.ReclaimedAt != nil {
		t.Errorf("claim = %+v, %v", next, err)
	}
	next, err = release(full)
	if err != nil || next.Status != "pending" || next.OwnerID != nil || next.LeasedUntil != nil {
		t.Errorf("release = %+v, %v", next, err)
	}

	change := func(cur messages.TaskRevision, p Patch) messages.TaskRevision {
		t.Helper()
		next, changed, err := update(tree, cur, p, clock)
		if err != nil || !changed {
			t.Fatalf("update(%+v): changed %v, %v", p, changed, err)
		}
		return next
	}
	got := change(full, Patch{Remove: []string{"description", "priority", "leased_until"}, Metadata: map[string]*string{"a": nil, "b": ptr(""), "c": ptr("3")}})
	if got.Description != "" || got.Priority != nil || got.LeasedUntil != nil || !reflect.DeepEqual(got.Metadata, map[string]string{"c": "3"}) {
		t.Errorf("removals = %+v", got)
	}
	if got = change(full, Patch{Remove: []string{"metadata"}}); got.Metadata != nil {
		t.Errorf("metadata removed = %v", got.Metadata)
	}
	if got = change(full, Patch{Status: ptr("completed")}); got.LeasedUntil != nil || got.OwnerID == nil {
		t.Errorf("completed = %+v", got)
	}
	if got = change(full, Patch{Status: ptr("pending")}); got.LeasedUntil != nil || got.OwnerID != nil {
		t.Errorf("pending = %+v", got)
	}
	if got = change(full, Patch{Status: ptr("pending"), Owner: ptr[int64](9)}); got.OwnerID == nil || *got.OwnerID != 9 {
		t.Errorf("pending with an owner = %+v", got)
	}
	if got = change(mark(task(2, "pending")), Patch{Subject: ptr("t")}); got.ReclaimedFrom == nil {
		t.Errorf("the reclaim mark was dropped: %+v", got)
	}
	if got = change(mark(task(2, "pending")), Patch{Status: ptr("completed")}); got.ReclaimedFrom != nil || got.ReclaimedAt != nil {
		t.Errorf("leaving pending kept the mark: %+v", got)
	}
	if got = change(mark(task(2, "pending")), Patch{Owner: ptr[int64](9)}); got.ReclaimedFrom != nil {
		t.Errorf("an owner kept the mark: %+v", got)
	}
	// A new parent puts the task last below it.
	if got = change(task(3, "pending"), Patch{Parent: ptr[int64](2)}); *got.ParentID != 2 || got.Rank <= "a" {
		t.Errorf("new parent = %+v", got)
	}
	child := task(11, "pending")
	child.ParentID, child.Rank = ptr[int64](2), "a"
	if got = change(child, Patch{Remove: []string{"parent"}}); got.ParentID != nil || got.Rank <= "f" {
		t.Errorf("to the top level = %+v", got)
	}
	if got = change(task(2, "pending"), Patch{After: ptr[int64](3)}); got.Rank <= "f" {
		t.Errorf("after 3: rank %q", got.Rank)
	}

	leased := task(2, "in_progress")
	leased.LeasedUntil, leased.Metadata = &later, map[string]string{"a": "1"}
	for name, p := range map[string]Patch{
		"empty":                      {},
		"absent fields removed":      {Remove: []string{"description", "priority", "parent", "before", "after", "context"}},
		"the same values":            {Subject: ptr("s"), Status: ptr("in_progress"), Owner: ptr[int64](7), LeasedUntil: ptr(later), Metadata: map[string]*string{"a": ptr("1"), "z": nil}},
		"where it already is after":  {After: ptr[int64](1)},
		"where it already is before": {Before: ptr[int64](3)},
	} {
		if _, changed, err := update(tree, leased, p, clock); err != nil || changed {
			t.Errorf("%s: changed %v, %v", name, changed, err)
		}
	}
	if _, changed, err := update(tree, comment, Patch{Remove: []string{"before", "after", "description"}}, clock); err != nil || changed {
		t.Errorf("comment: changed %v, %v", changed, err)
	}
}
