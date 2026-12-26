package tasks

import (
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/messages"
)

// The rules of a task write. Nothing here reads or writes the database.

// OwnerReason is the one reason of every refused owner (task-11).
const OwnerReason = "must be a live agent or human you can see"

// The other reasons of a validation refusal. Each is one answer for every
// cause, so that it says nothing about tasks the request did not name.
const (
	parentReason   = "not a usable parent"
	siblingReason  = "not a sibling"
	priorityReason = "must be 0 to 4"
	leaseReason    = "must be a future time, on a task that is in_progress"
	metadataReason = "more than 32 entries"
	commentReason  = "not allowed on a comment"
	removeReason   = "cannot be removed"
	twiceRefReason = "names one reference twice"
	twiceReason    = "names one task twice"
	fullReason     = "a named task would hold more than 32 references"
	deferredReason = "give deferred true or deferred_until"
	bothReason     = "give deferred or deferred_until, not both"
	untilReason    = "must be a future time"
)

const maxDepth = 8 // task-20

// transitions is task-10: the statuses each status may change to.
var transitions = map[string][]string{
	"pending":     {"in_progress", "completed", "rejected"},
	"in_progress": {"pending", "completed", "rejected"},
	"completed":   {"pending"},
	"rejected":    {"pending"},
}

// NewTask is a task or comment to create.
type NewTask struct {
	Comment               bool
	Subject, Description  string
	Metadata              map[string]string
	Owner                 *int64
	Priority              *int
	Parent, Before, After *int64
	References            []messages.TaskRef
	Blocks                []Link // tasks that get a blocked_by reference to this one (task-22)
	Deferral              Deferral
}

// Deferral is a request's deferral: at most one form (task-50).
type Deferral struct {
	Indefinite bool
	Until      *time.Time
}

// Patch is an update: a set pointer is a value, and Remove names the members
// the request sent as null (middleware.PatchNulls). References is not one of
// them: an empty list removes the references.
type Patch struct {
	Subject, Description, Status *string
	Owner, Parent, Before, After *int64
	Priority                     *int
	LeasedUntil                  *time.Time
	Metadata                     map[string]*string  // a nil value removes the key
	References                   *[]messages.TaskRef // replaces the list whole; nil: not named
	Blocks                       []Link              // tasks that get a blocked_by reference to this one (task-22)
	Held                         []messages.TaskRef  // named references accepted only because the task holds them
	Remove                       []string
}

func invalid(member, reason string) error { return &Refusal{Member: member, Word: reason} }

func conflict(word string) error { return &Refusal{Word: word} }

// id is the task an optional id names, 0 when none.
func id(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// newTask is the first revision of n, without its ids.
func newTask(t *Tree, n NewTask) (messages.TaskRevision, error) {
	r := messages.TaskRevision{
		Revision: 1, Comment: n.Comment, Subject: n.Subject, Description: n.Description, Metadata: n.Metadata,
		OwnerID: n.Owner, Priority: n.Priority, ParentID: n.Parent, References: n.References,
	}
	if n.Comment {
		switch {
		case n.Parent == nil:
			return r, invalid("parent", parentReason)
		case n.Owner != nil:
			return r, invalid("owner", commentReason)
		case n.Priority != nil:
			return r, invalid("priority", commentReason)
		case n.Before != nil:
			return r, invalid("before", commentReason)
		case n.After != nil:
			return r, invalid("after", commentReason)
		case len(n.References) > 0:
			return r, invalid("references", commentReason)
		case len(n.Blocks) > 0:
			return r, invalid("blocks", commentReason)
		case n.Deferral.Indefinite:
			return r, invalid("deferred", commentReason)
		case n.Deferral.Until != nil:
			return r, invalid("deferred_until", commentReason)
		}
	}
	if err := checkDependencies(n.References, n.Blocks); err != nil {
		return r, err
	}
	if n.Parent != nil {
		if _, ok := t.Node(*n.Parent); !ok || (!n.Comment && t.Depth(*n.Parent) >= maxDepth) {
			return r, invalid("parent", parentReason)
		}
	}
	if err := checkPriority(n.Priority); err != nil {
		return r, err
	}
	entries := 0
	for _, v := range n.Metadata {
		if v != "" {
			entries++
		}
	}
	if entries > messages.MaxMetadataEntries {
		return r, invalid("metadata", metadataReason)
	}
	if n.Comment {
		return r, nil
	}
	r.Status = "pending"
	var err error
	r.Rank, err = place(t, id(n.Parent), 0, n.Before, n.After)
	return r, err
}

func checkPriority(p *int) error {
	if p != nil && (*p < 0 || *p > 4) {
		return invalid("priority", priorityReason)
	}
	return nil
}

// checkDependencies refuses a reference given twice and a task named twice in
// blocks.
func checkDependencies(refs []messages.TaskRef, blocks []Link) error {
	seen := map[messages.TaskRef]bool{}
	for _, r := range refs {
		if seen[r] {
			return invalid("references", twiceRefReason)
		}
		seen[r] = true
	}
	named := map[int64]bool{}
	for _, l := range blocks {
		if named[l.Task] {
			return invalid("blocks", twiceReason)
		}
		named[l.Task] = true
	}
	return nil
}

// blockers is the targets that refs holds as blocked_by.
func blockers(refs []messages.TaskRef) (targets []int64) {
	for _, r := range refs {
		if r.Type == "blocked_by" {
			targets = append(targets, r.Target)
		}
	}
	return targets
}

// addsBlocker reports whether next holds a blocked_by edge that cur does not.
func addsBlocker(cur, next []messages.TaskRef) bool {
	old := blockers(cur)
	return slices.ContainsFunc(blockers(next), func(target int64) bool { return !slices.Contains(old, target) })
}

// gains reports whether a blocks entry of task (0 while it is being created)
// writes a revision of its target cur: one more blocked_by reference, unless
// cur already holds it.
func gains(cur messages.TaskRevision, task int64) (bool, error) {
	switch {
	case cur.Comment:
		return false, invalid("blocks", commentReason)
	case slices.Contains(cur.References, messages.TaskRef{Type: "blocked_by", Target: task}):
		return false, nil
	case len(cur.References) >= messages.MaxTaskReferences:
		return false, invalid("blocks", fullReason)
	}
	return true, nil
}

// place is the rank that puts self (0 for a new task) under parent: before or
// after the named sibling, else last. A task already there keeps its rank.
func place(t *Tree, parent, self int64, before, after *int64) (string, error) {
	if before != nil && after != nil {
		return "", invalid("after", "give before or after, not both")
	}
	siblings := t.Children(parent)
	index := func(of int64) int {
		return slices.IndexFunc(siblings, func(n Node) bool { return n.ID == of })
	}
	at := len(siblings) // the position self goes to
	switch {
	case before != nil:
		if at = index(*before); at < 0 || *before == self {
			return "", invalid("before", siblingReason)
		}
	case after != nil:
		i := index(*after)
		if i < 0 || *after == self {
			return "", invalid("after", siblingReason)
		}
		at = i + 1
	}
	if i := index(self); i >= 0 && (i == at || i == at-1) {
		return siblings[i].Rank, nil
	}
	var lo, hi string
	if at > 0 {
		lo = siblings[at-1].Rank
	}
	if at < len(siblings) {
		hi = siblings[at].Rank
	}
	rank, ok := Between(lo, hi)
	if !ok {
		return "", conflict("no_rank")
	}
	return rank, nil
}

// lease is until as it is stored, refused unless it is in the future of the
// database clock and the task is in progress (task-14).
func lease(until *time.Time, status string, now time.Time) (*time.Time, error) {
	if until == nil {
		return nil, nil
	}
	t := until.UTC().Truncate(time.Millisecond)
	if status != "in_progress" || !t.After(now) {
		return nil, invalid("leased_until", leaseReason)
	}
	return &t, nil
}

// deferral is d as it is stored, refused when it gives both forms or a time
// that is not in the future of the database clock (task-50). now is used only
// with d.Until.
func deferral(d Deferral, now time.Time) (indefinite bool, until *time.Time, err error) {
	switch {
	case d.Until == nil:
		return d.Indefinite, nil, nil
	case d.Indefinite:
		return false, nil, invalid("deferred", bothReason)
	}
	t := d.Until.UTC().Truncate(time.Millisecond)
	if !t.After(now) {
		return false, nil, invalid("deferred_until", untilReason)
	}
	return false, &t, nil
}

// isDeferred reports whether r's own deferral holds, either form.
func isDeferred(r messages.TaskRevision) bool { return r.Deferred || r.DeferredUntil != nil }

// deferTask is the revision that defers cur as d says (task-50), and whether it
// differs: the same form and value changes nothing.
func deferTask(cur messages.TaskRevision, d Deferral, now time.Time) (messages.TaskRevision, bool, error) {
	if !d.Indefinite && d.Until == nil {
		return cur, false, invalid("deferred", deferredReason)
	}
	indefinite, until, err := deferral(d, now)
	switch {
	case err != nil:
		return cur, false, err
	case cur.Comment:
		return cur, false, conflict("comment")
	case cur.Status != "pending":
		return cur, false, conflict("not_pending")
	}
	next := cur
	next.Deferred, next.DeferredUntil = indefinite, until
	same := indefinite == cur.Deferred && (until == nil) == (cur.DeferredUntil == nil) && (until == nil || until.Equal(*cur.DeferredUntil))
	return next, !same, nil
}

// undefer is the revision that clears both forms of cur's deferral (task-51).
func undefer(cur messages.TaskRevision) (messages.TaskRevision, bool) {
	next := cur
	next.Deferred, next.DeferredUntil = false, nil
	return next, isDeferred(cur)
}

// claim is the revision that makes caller the owner of cur (task-12), which
// blocked says is blocked (task-33).
func claim(cur messages.TaskRevision, blocked bool, caller int64, until *time.Time, now time.Time) (messages.TaskRevision, error) {
	switch {
	case cur.Comment:
		return cur, conflict("comment")
	case cur.Status != "pending":
		return cur, conflict("not_pending")
	case cur.OwnerID != nil && *cur.OwnerID != caller:
		return cur, conflict("owned")
	case blocked:
		return cur, conflict("blocked")
	case isDeferred(cur):
		return cur, conflict("deferred")
	}
	next := cur
	next.Status, next.OwnerID = "in_progress", &caller
	next.ReclaimedFrom, next.ReclaimedAt = nil, nil
	var err error
	next.LeasedUntil, err = lease(until, next.Status, now)
	return next, err
}

// release is the revision that returns cur to pending (task-13).
func release(cur messages.TaskRevision) (messages.TaskRevision, error) {
	if cur.Status != "in_progress" { // a comment has no status
		return cur, conflict("not_in_progress")
	}
	next := cur
	next.Status, next.OwnerID, next.LeasedUntil = "pending", nil, nil
	return next, nil
}

// update is the revision that p makes of cur, and whether any stored field
// other than the context differs (task-60, task-61).
func update(t *Tree, cur messages.TaskRevision, p Patch, now time.Time) (messages.TaskRevision, bool, error) {
	removed := func(member string) bool { return slices.Contains(p.Remove, member) }
	for _, member := range []string{"subject", "status"} {
		if removed(member) {
			return cur, false, invalid(member, removeReason)
		}
	}
	if cur.Comment {
		// before and after sent as null do nothing (api-04).
		for _, m := range []struct {
			name  string
			named bool
		}{
			{"status", p.Status != nil},
			{"owner", p.Owner != nil || removed("owner")},
			{"priority", p.Priority != nil || removed("priority")},
			{"parent", p.Parent != nil || removed("parent")},
			{"before", p.Before != nil},
			{"after", p.After != nil},
			{"leased_until", p.LeasedUntil != nil || removed("leased_until")},
			{"references", p.References != nil},
			{"blocks", len(p.Blocks) > 0},
		} {
			if m.named {
				return cur, false, invalid(m.name, commentReason)
			}
		}
	}

	var named []messages.TaskRef
	if p.References != nil {
		named = *p.References
	}
	if err := checkDependencies(named, p.Blocks); err != nil {
		return cur, false, err
	}

	next := cur
	if p.References != nil {
		next.References = nil // an empty list is stored as none
		if len(named) > 0 {
			next.References = named
		}
	}
	if p.Subject != nil {
		next.Subject = *p.Subject
	}
	if removed("description") {
		next.Description = ""
	} else if p.Description != nil {
		next.Description = *p.Description
	}
	meta := maps.Clone(cur.Metadata)
	if removed("metadata") {
		meta = nil
	}
	for k, v := range p.Metadata {
		switch {
		case v == nil || *v == "":
			delete(meta, k)
		case meta == nil:
			meta = map[string]string{k: *v}
		default:
			meta[k] = *v
		}
	}
	if len(meta) > messages.MaxMetadataEntries {
		return cur, false, invalid("metadata", metadataReason)
	}
	if len(meta) == 0 {
		meta = nil
	}
	next.Metadata = meta

	if !cur.Comment {
		if err := updateTask(t, cur, &next, p, now); err != nil {
			return cur, false, err
		}
	}
	return next, !reflect.DeepEqual(next, cur), nil
}

// updateTask applies to next what a comment does not have: status, owner,
// priority, place in the tree and lease.
func updateTask(t *Tree, cur messages.TaskRevision, next *messages.TaskRevision, p Patch, now time.Time) error {
	removed := func(member string) bool { return slices.Contains(p.Remove, member) }
	if p.Status != nil && *p.Status != cur.Status {
		if isDeferred(cur) {
			return conflict("deferred")
		}
		if !slices.Contains(transitions[cur.Status], *p.Status) {
			return conflict("transition")
		}
		next.Status = *p.Status
	}
	switch {
	case p.Owner != nil:
		next.OwnerID = p.Owner
	case removed("owner") || (next.Status == "pending" && cur.Status != "pending"):
		next.OwnerID = nil
	}
	if next.Status == "in_progress" && next.OwnerID == nil {
		return invalid("owner", OwnerReason)
	}
	if p.Owner != nil || (cur.Status == "pending" && next.Status != "pending") {
		next.ReclaimedFrom, next.ReclaimedAt = nil, nil
	}

	if removed("priority") {
		next.Priority = nil
	} else if p.Priority != nil {
		if err := checkPriority(p.Priority); err != nil {
			return err
		}
		next.Priority = p.Priority
	}

	parent := cur.ParentID
	if removed("parent") {
		parent = nil
	} else if p.Parent != nil {
		parent = p.Parent
	}
	moved := id(parent) != id(cur.ParentID)
	if moved && parent != nil {
		if _, ok := t.Node(*parent); !ok || *parent == cur.TaskID || t.IsAncestor(cur.TaskID, *parent) ||
			t.Depth(*parent)+t.Height(cur.TaskID) > maxDepth {
			return invalid("parent", parentReason)
		}
	}
	if moved {
		next.ParentID = parent
	}
	if moved || p.Before != nil || p.After != nil {
		rank, err := place(t, id(parent), cur.TaskID, p.Before, p.After)
		if err != nil {
			return err
		}
		next.Rank = rank
	}

	until, err := lease(p.LeasedUntil, next.Status, now)
	switch {
	case err != nil:
		return err
	case until != nil:
		if cur.LeasedUntil == nil || !cur.LeasedUntil.Equal(*until) {
			next.LeasedUntil = until
		}
	case removed("leased_until") || next.Status != "in_progress":
		next.LeasedUntil = nil
	}
	return nil
}
