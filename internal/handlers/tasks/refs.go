package tasks

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/messages"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	storetasks "github.com/ericfitz/agentmesh/internal/store/tasks"
)

// Nothing here calls kit.NoteChannel: only the request's own list is logged,
// by its operation (log-02).

// dependencies turns a request's references and blocks into the store's. An
// entry without a channel is in the request's list. named is each reference's
// target and list.
func dependencies(own int64, references *[]api.TaskReferenceInput, blocks *[]api.TaskLinkInput) (refs []messages.TaskRef, named, blocked []storetasks.Link) {
	listOf := func(channel *api.ChannelId) int64 {
		if channel == nil {
			return own
		}
		return *channel
	}
	if references != nil {
		for _, r := range *references {
			refs = append(refs, messages.TaskRef{Type: string(r.Type), Target: r.Task})
			named = append(named, storetasks.Link{Task: r.Task, List: listOf(r.Channel)})
		}
	}
	if blocks != nil {
		for _, l := range *blocks {
			blocked = append(blocked, storetasks.Link{Task: l.Task, List: listOf(l.Channel)})
		}
	}
	return refs, named, blocked
}

// targets decides every list other than own that the request names, in request
// order (a reference: read; a blocks entry: write), then checks that every
// named task is in its list. It returns the lists of the blocks entries other
// than own, each with the caller's subscription, which the locked decision
// needs. An unknown list, a hidden one and a task not in its list are one
// not_found (task-21, task-22).
//
// refs and named are the same references. One that fails either check passes
// anyway when task already holds it, by type and task, and is returned in kept:
// the store requires the task still to hold it under its lock. task is 0, which
// holds nothing, on create and for a caller who may not read own. The channel
// given with a kept one is not looked at further, so the answer says nothing
// about where its target is, and it is left out of checkedNamed.
func (h Handlers) targets(ctx context.Context, p access.Principal, own, task int64, refs []messages.TaskRef, named, blocks []storetasks.Link) (blockLists map[int64]bool, kept []messages.TaskRef, checkedNamed []storetasks.Link, err error) {
	var stored []messages.TaskRef
	read := false
	held := func(i int) (bool, error) {
		if i >= len(refs) { // a blocks entry
			return false, nil
		}
		if !read {
			if stored, err = h.s.Tasks.References(ctx, h.d.DB.SQL(), own, task); err != nil {
				return false, kit.Problem(h.d, err)
			}
			read = true
		}
		return slices.Contains(stored, refs[i]), nil
	}
	// pass keeps the i-th entry, or returns why it is refused.
	pass := func(i int, refused error) error {
		ok, err := held(i)
		if err != nil {
			return err
		}
		if !ok {
			return refused
		}
		kept = append(kept, refs[i])
		return nil
	}
	missing := problem.New(problem.NotFound, "The object was not found.")
	links := slices.Concat(named, blocks)
	decided := make([]bool, len(links)) // kept without a further check
	blockLists = map[int64]bool{}
	for i, l := range links {
		if l.List == own {
			continue
		}
		write := i >= len(named)
		ch, acl, sub, err := h.s.Channels.Load(ctx, h.d.DB.SQL(), p.IdentityID(), l.List)
		var refused error
		switch {
		case errors.Is(err, ports.ErrNotFound):
			refused = kit.Problem(h.d, err)
		case err != nil:
			return nil, nil, nil, kit.Problem(h.d, err)
		default:
			if dec := access.TaskTarget(p, write, ch.View, acl, sub, h.d.Settings.Access); !dec.Allowed() {
				refused = kit.Denied(dec)
			}
		}
		if refused != nil {
			if err := pass(i, refused); err != nil {
				return nil, nil, nil, err
			}
			decided[i] = true
			continue
		}
		if write {
			blockLists[l.List] = sub
		}
	}
	for i, l := range links {
		if decided[i] {
			continue
		}
		ok, err := h.s.Tasks.Holds(ctx, h.d.DB.SQL(), []storetasks.Link{l})
		if err != nil {
			return nil, nil, nil, kit.Problem(h.d, err)
		}
		if !ok {
			if err := pass(i, missing); err != nil {
				return nil, nil, nil, err
			}
			decided[i] = true
		}
	}
	for i, l := range named {
		if !decided[i] {
			checkedNamed = append(checkedNamed, l)
		}
	}
	return blockLists, kept, checkedNamed, nil
}

// readers decides, once each, whether p may read the task lists on q. A list
// that is gone is not readable. denied records the refusal for each unreadable
// list (ports.ErrNotFound when gone, else kit.Denied) so a write can refuse
// new cross-list references from the same load.
func (h Handlers) readers(ctx context.Context, q dialect.Queryer, p access.Principal, lists []int64) (readable map[int64]bool, denied map[int64]error, err error) {
	readable, denied = map[int64]bool{}, map[int64]error{}
	for _, list := range lists {
		if _, done := readable[list]; done {
			continue
		}
		ch, acl, sub, err := h.s.Channels.Load(ctx, q, p.IdentityID(), list)
		if errors.Is(err, ports.ErrNotFound) {
			readable[list] = false
			denied[list] = ports.ErrNotFound
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if dec := access.TaskTarget(p, false, ch.View, acl, sub, h.d.Settings.Access); dec.Allowed() {
			readable[list] = true
		} else {
			readable[list] = false
			denied[list] = kit.Denied(dec)
		}
	}
	return readable, denied, nil
}

// view decides which lists of a response p may read, and returns that
// decision. It decides own, the lists in also (the request's blocks lists), the
// lists of named and of the references of tasks and targets, and the lists
// that name one of tasks.
//
// It then brings up to date the lists in also, and each readable list of named
// or of a reference, because the response shows the status of its tasks. A
// list that only names one of tasks is never brought up to date.
//
// targets must come from references stored on tasks of own, never from the
// request.
func (h Handlers) view(ctx context.Context, p *access.Principal, own int64, tasks, targets []int64, named []storetasks.Link, also []int64) (map[int64]bool, error) {
	shown, naming, err := h.s.Tasks.Lists(ctx, h.d.DB.SQL(), own, tasks, targets)
	if err != nil {
		return nil, err
	}
	for _, l := range named {
		shown = append(shown, l.List)
	}
	readable, _, err := h.readers(ctx, h.d.DB.SQL(), *p, slices.Concat([]int64{own}, shown, naming, also))
	if err != nil {
		return nil, err
	}
	for _, list := range shown {
		if list != own && readable[list] {
			also = append(also, list)
		}
	}
	swept, err := h.current(ctx, also...)
	if err != nil {
		return nil, err
	}
	if swept {
		if err := h.refreshCaller(ctx, p); err != nil {
			return nil, err
		}
		// Re-decide previously readable lists after the sweep; lists not
		// readable before stay false so unswept lists are never shown.
		var toCheck []int64
		for list, may := range readable {
			if may {
				toCheck = append(toCheck, list)
			}
		}
		slices.Sort(toCheck)
		fresh, _, err := h.readers(ctx, h.d.DB.SQL(), *p, toCheck)
		if err != nil {
			return nil, err
		}
		readable = fresh
	}
	return readable, nil
}

// show resolves p's view of items read from own (task-23). A list that came to
// name a task after it was decided is shown as not readable.
func (h Handlers) show(ctx context.Context, p access.Principal, own int64, items []storetasks.Item) error {
	var tasks, targets []int64
	for _, it := range items {
		if it.Derived {
			tasks = append(tasks, it.TaskID)
			continue
		}
		for _, r := range it.References {
			targets = append(targets, r.Target)
		}
	}
	readable, err := h.view(ctx, &p, own, tasks, targets, nil, nil)
	if err != nil {
		return err
	}
	return h.s.Tasks.Show(ctx, h.d.DB.SQL(), items, readable)
}

// lockLists locks own and the blocks lists, each once, in ascending id, and
// decides every blocks list again on the ACL and subscription it locked. It
// returns own's view, ACL and subscription for the operation's own decision.
func (h Handlers) lockLists(ctx context.Context, tx *sql.Tx, lp access.Principal, own int64, blockLists map[int64]bool) (view access.ChannelView, entries []access.Entry, ownSub bool, err error) {
	lists := append(slices.Collect(maps.Keys(blockLists)), own)
	slices.Sort(lists)
	for _, list := range lists {
		ch, acl, sub, err := kit.LockChannel(ctx, tx, h.s.Channels, lp.IdentityID(), list)
		if err != nil {
			return view, nil, false, err
		}
		if list == own {
			view, entries, ownSub = ch, acl, sub
			continue
		}
		if dec := access.TaskTarget(lp, true, ch, acl, sub, h.d.Settings.Access); !dec.Allowed() {
			return view, nil, false, kit.Denied(dec)
		}
	}
	return view, entries, ownSub, nil
}
