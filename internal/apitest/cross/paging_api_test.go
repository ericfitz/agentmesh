//go:build apitest

package cross

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/cursor"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/storetest"
)

// Tests here cover the three paged lists (listIdentities, listChannels and
// listEnrollmentTokens) through the API (api-40, api-41, api-21, glossary-12).
// They use no t.Parallel: each starts an instance over the run's shared schema.
// Every name carries a fresh Unique prefix and no test deletes a row it did
// not create, so a rerun in the same schema passes. Prefixes start with "zz" so
// the items a test creates sort after nearly everything else; the exceptions
// are "aa" (to sort before the inbox names), and "zzy" and "zzz" (to sort after
// every "zz_" name).

// maxWalkPages and maxOnePerPage stop a walk whose cursor does not advance.
const (
	maxWalkPages  = 2000
	maxOnePerPage = 60
)

// item is the part of a list item the three lists share.
type item struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Admin bool   `json:"admin"`
	Scope *int64 `json:"scope"`
}

type pageBody struct {
	Items      []item  `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// world is what one list's builder created for a test.
type world struct {
	caller fixture.Agent           // a caller that may list and sees every created item
	ids    []int64                 // the created items, in list order
	start  *cursor.Position        // a position before the first created item; nil when none is expressible
	add    func(name string) int64 // creates one more item; a token list ignores name
	remove func(id int64)          // makes an item leave the caller's list; nil when the list has none
}

// kase is one of the three lists.
type kase struct {
	name   string
	path   string
	byName bool // ordered by name bytes, then id; otherwise by id
	// names are the names build is given; a token list uses only their number.
	names []string
	// build creates one item per name (created in a shuffled order); a token
	// list creates len(names) tokens.
	build func(t *testing.T, in *apitest.Instance, names []string) *world
}

// mixed names in byte order: "-" < "." < "/" < "0" < "_" < "a". A locale
// collation orders at least one pair differently. Names are used as given
// after the list's prefix; the identity list has no "/" form.
var (
	identityNames = []string{"a-b", "a.b", "a0", "a_b", "aa", "b", "c"}
	channelNames  = []string{"a-b", "a.b", "a/b", "a0", "a_b", "aa", "b"}
)

// shuffled returns the indexes 0..n-1 in a fixed order that is not ascending:
// the odd ones, then the even ones descending.
func shuffled(n int) []int {
	var out []int
	for i := 1; i < n; i += 2 {
		out = append(out, i)
	}
	for i := n - 1; i >= 0; i-- {
		if i%2 == 0 {
			out = append(out, i)
		}
	}
	return out
}

func kases() []kase {
	return []kase{
		{name: "listIdentities", path: "/v1/identities", byName: true, names: identityNames, build: buildIdentities},
		{name: "listChannels", path: "/v1/channels", byName: true, names: channelNames, build: buildChannels},
		{name: "listEnrollmentTokens", path: "/v1/enrollment-tokens", names: identityNames, build: buildTokens},
	}
}

func retire(t *testing.T, in *apitest.Instance, id int64) {
	t.Helper()
	d := in.Env.DB.Dialect()
	if _, err := in.Env.DB.SQL().ExecContext(t.Context(), "UPDATE identities SET retired_at = "+d.Now()+" WHERE id = "+d.Placeholder(1), id); err != nil {
		t.Fatalf("retire %d: %v", id, err)
	}
}

// buildIdentities creates one agent per name in a scope of its own; the agent
// with the greatest name is the caller. The caller sees the scope's agents and
// the administrators.
func buildIdentities(t *testing.T, in *apitest.Instance, names []string) *world {
	t.Helper()
	prefix := in.Env.Unique("zz")
	scope := fixture.NewScope(t, in.Env, prefix)
	sorted := slices.Clone(names)
	sort.Strings(sorted)
	agents := make([]fixture.Agent, len(sorted))
	for _, i := range shuffled(len(sorted)) {
		agents[i] = fixture.NewAgent(t, in.Env, fixture.WithName(prefix+"-"+sorted[i]), fixture.WithScope(scope))
	}
	w := &world{caller: agents[len(agents)-1], start: &cursor.Position{Name: prefix, ID: 1}}
	for _, a := range agents {
		w.ids = append(w.ids, a.ID)
	}
	w.add = func(name string) int64 {
		return fixture.NewAgent(t, in.Env, fixture.WithName(prefix+"-"+name), fixture.WithScope(scope)).ID
	}
	w.remove = func(id int64) { retire(t, in, id) }
	return w
}

func createChat(t *testing.T, in *apitest.Instance, a fixture.Agent, name string) int64 {
	t.Helper()
	var out struct {
		ID int64 `json:"id"`
	}
	if status := in.JSON(t, "POST", "/v1/channels", &a, map[string]any{"name": name, "kind": "chat"}, &out); status != 201 || out.ID <= 0 {
		t.Fatalf("create channel %q: status %d id %d", name, status, out.ID)
	}
	return out.ID
}

// buildChannels creates one chat per name in a scope of its own, created by a
// scoped agent that is the caller.
func buildChannels(t *testing.T, in *apitest.Instance, names []string) *world {
	t.Helper()
	return buildChannelsIn(t, in, in.Env.Unique("zz"), names)
}

// buildChannelsIn is buildChannels with the scope prefix given.
func buildChannelsIn(t *testing.T, in *apitest.Instance, prefix string, names []string) *world {
	t.Helper()
	creator := fixture.NewAgent(t, in.Env, fixture.WithScope(fixture.NewScope(t, in.Env, prefix)))
	sorted := slices.Clone(names)
	sort.Strings(sorted)
	ids := make([]int64, len(sorted))
	for _, i := range shuffled(len(sorted)) {
		ids[i] = createChat(t, in, creator, prefix+"/"+sorted[i])
	}
	w := &world{caller: creator, ids: ids, start: &cursor.Position{Name: prefix, ID: 1}}
	w.add = func(name string) int64 { return createChat(t, in, creator, prefix+"/"+name) }
	w.remove = func(id int64) {
		if err := channels.SetACLForTest(t.Context(), in.Env.DB, id, nil); err != nil {
			t.Fatalf("hide channel %d: %v", id, err)
		}
	}
	return w
}

func createToken(t *testing.T, in *apitest.Instance, adm fixture.Agent) int64 {
	t.Helper()
	var out struct {
		Token struct {
			ID int64 `json:"id"`
		} `json:"enrollment_token"`
	}
	if status := in.JSON(t, "POST", "/v1/enrollment-tokens", &adm, map[string]any{"uses": 1}, &out); status != 201 || out.Token.ID <= 0 {
		t.Fatalf("create enrollment token: status %d id %d", status, out.Token.ID)
	}
	return out.Token.ID
}

// buildTokens creates len(names) tokens; an administrator is the caller. A
// token cannot be removed (revoking keeps it listed, identity-54).
func buildTokens(t *testing.T, in *apitest.Instance, names []string) *world {
	t.Helper()
	adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	w := &world{caller: adm}
	for range names {
		w.ids = append(w.ids, createToken(t, in, adm))
	}
	if first := w.ids[0]; first > 1 {
		w.start = &cursor.Position{ID: first - 1}
	}
	w.add = func(string) int64 { return createToken(t, in, adm) }
	return w
}

// validPos is a position every list of k accepts.
func (w *world) validPos(k kase) cursor.Position {
	if w.start != nil {
		return *w.start
	}
	if k.byName {
		return cursor.Position{Name: "zz", ID: 1}
	}
	return cursor.Position{ID: 1}
}

func dbNow(t *testing.T, in *apitest.Instance) time.Time {
	t.Helper()
	now, err := in.Env.DB.Now(t.Context())
	if err != nil {
		t.Fatalf("database clock: %v", err)
	}
	return now
}

func cursorQ(c string) string { return "cursor=" + url.QueryEscape(c) }

// list does GET path?query as caller.
func list(t *testing.T, in *apitest.Instance, path string, caller fixture.Agent, query string) (int, pageBody, []byte) {
	t.Helper()
	status, raw := in.Do(t, "GET", path+"?"+query, &caller, nil)
	var pg pageBody
	if status == 200 {
		if err := json.Unmarshal(raw, &pg); err != nil {
			t.Fatalf("GET %s?%.80s: not a page (%s)", path, query, apitest.Redact(raw))
		}
		if pg.Items == nil {
			t.Fatalf("GET %s?%.80s: a page with no items member: %s", path, query, apitest.Redact(raw))
		}
	}
	return status, pg, raw
}

func mustList(t *testing.T, in *apitest.Instance, path string, caller fixture.Agent, query string) pageBody {
	t.Helper()
	status, pg, raw := list(t, in, path, caller, query)
	if status != 200 {
		t.Fatalf("GET %s?%.80s: status %d %s", path, query, status, apitest.Redact(raw))
	}
	return pg
}

// less is the list order: name bytes then id, or id.
func less(k kase, a, b item) bool {
	if k.byName && a.Name != b.Name {
		return a.Name < b.Name
	}
	return a.ID < b.ID
}

// checkCursor fails for a cursor over 2048 bytes (api-40).
func checkCursor(t *testing.T, c string) {
	t.Helper()
	if len(c) == 0 || len(c) > 2048 {
		t.Fatalf("cursor is %d bytes, want 1 to 2048", len(c))
	}
}

// collect pages path as caller under query and returns every item.
func collect(t *testing.T, in *apitest.Instance, path string, caller fixture.Agent, query string) []item {
	t.Helper()
	var all []item
	next := query
	for range maxWalkPages {
		pg := mustList(t, in, path, caller, "limit=200&"+next)
		all = append(all, pg.Items...)
		if pg.NextCursor == nil {
			return all
		}
		next = query + "&" + cursorQ(*pg.NextCursor)
	}
	t.Fatalf("%s: the walk did not end", path)
	return nil
}

// walkAll pages through the whole list as caller, at limit per page, with no
// start cursor; it fails for a repeat, a break in the order, an oversized
// cursor, an empty page that has a successor, or a last page with a cursor.
func walkAll(t *testing.T, in *apitest.Instance, k kase, caller fixture.Agent, limit int) []item {
	t.Helper()
	var all []item
	query := fmt.Sprintf("limit=%d", limit)
	for range maxWalkPages {
		pg := mustList(t, in, k.path, caller, query)
		if len(pg.Items) > limit {
			t.Fatalf("%s: %d items on a page of limit %d", k.name, len(pg.Items), limit)
		}
		for _, it := range pg.Items {
			if len(all) > 0 && !less(k, all[len(all)-1], it) {
				t.Fatalf("%s: item %+v after %+v is a repeat or out of order", k.name, it, all[len(all)-1])
			}
			all = append(all, it)
		}
		if pg.NextCursor == nil {
			return all
		}
		checkCursor(t, *pg.NextCursor)
		if len(pg.Items) == 0 {
			t.Fatalf("%s: an empty page that has a next_cursor", k.name)
		}
		query = fmt.Sprintf("limit=%d&%s", limit, cursorQ(*pg.NextCursor))
	}
	t.Fatalf("%s: the walk did not end", k.name)
	return nil
}

func idsOf(items []item) map[int64]bool {
	m := make(map[int64]bool, len(items))
	for _, it := range items {
		m[it.ID] = true
	}
	return m
}

// validationReasons checks a validation answer and returns the reasons it gives
// for member.
func validationReasons(t *testing.T, in *apitest.Instance, status int, raw []byte, member string) []string {
	t.Helper()
	code, _, errs := in.Problem(t, raw)
	if status != 400 || code != "validation" {
		t.Fatalf("got %d %s, want 400 validation", status, apitest.Redact(raw))
	}
	var reasons []string
	for _, e := range errs {
		if e["member"] == member {
			r, _ := e["reason"].(string)
			reasons = append(reasons, r)
		}
	}
	if len(reasons) == 0 {
		t.Fatalf("a validation answer with no error for member %q: %s", member, apitest.Redact(raw))
	}
	return reasons
}

func TestRule_api_40_Walk(t *testing.T) {
	for _, k := range kases() {
		t.Run(k.name, func(t *testing.T) {
			in := apitest.StartReal(t)
			if len(k.names) != 7 {
				t.Fatalf("test names: %d, want 7", len(k.names))
			}

			// A whole walk at the largest page: every item once, in order,
			// ours in their order, and the last page without a cursor.
			w := k.build(t, in, k.names)
			all := walkAll(t, in, k, w.caller, 200)
			var mine []int64
			for _, it := range all {
				if slices.Contains(w.ids, it.ID) {
					mine = append(mine, it.ID)
				}
			}
			if !slices.Equal(mine, w.ids) {
				t.Fatalf("the whole walk shows our items as %v, want %v", mine, w.ids)
			}

			// An exactly full last page has no next_cursor.
			before := all[len(all)-3]
			pos := cursor.Position{ID: before.ID}
			if k.byName {
				pos.Name = before.Name
			}
			last := mustList(t, in, k.path, w.caller, "limit=2&"+cursorQ(cursor.Encode(pos, dbNow(t, in))))
			if len(last.Items) != 2 || last.Items[1].ID != all[len(all)-1].ID || last.NextCursor != nil {
				t.Fatalf("the last page of 2: %+v, cursor %t, want the last 2 and no cursor", last.Items, last.NextCursor != nil)
			}

			// A walk at limit=1 from just before our items, with changes after
			// the second page.
			w = k.build(t, in, k.names)
			now := dbNow(t, in)
			query := "limit=1&" + cursorQ(cursor.Encode(w.validPos(k), now))
			if w.start == nil {
				query = "limit=1"
			}
			var (
				seen         []item
				injectedLow  int64
				removed      = map[int64]bool{}
				mutated      bool
				wantSeen     = map[int64]bool{}
				allWantedHit = func() bool {
					for id := range wantSeen {
						if !idsOf(seen)[id] {
							return false
						}
					}
					return true
				}
			)
			for _, id := range w.ids {
				wantSeen[id] = true
			}
			if w.remove != nil {
				removed[w.ids[3]] = true
				delete(wantSeen, w.ids[3])
			}
			for range maxOnePerPage {
				pg := mustList(t, in, k.path, w.caller, query)
				if len(pg.Items) > 1 {
					t.Fatalf("limit=1 gave %d items", len(pg.Items))
				}
				for _, it := range pg.Items {
					for _, s := range seen {
						if s.ID == it.ID {
							t.Fatalf("item %d appears on two pages", it.ID)
						}
					}
					if len(seen) > 0 && !less(k, seen[len(seen)-1], it) {
						t.Fatalf("item %+v after %+v is out of order", it, seen[len(seen)-1])
					}
					seen = append(seen, it)
				}
				if allWantedHit() || pg.NextCursor == nil {
					break
				}
				checkCursor(t, *pg.NextCursor)
				if len(pg.Items) != 1 {
					t.Fatalf("an empty page that has a next_cursor")
				}
				query = "limit=1&" + cursorQ(*pg.NextCursor)
				if len(seen) == 2 && !mutated {
					mutated = true
					if k.byName {
						injectedLow = w.add("a-a") // sorts before everything seen
					}
					w.add("b0") // sorts after the position: it may appear, once
					if w.remove != nil {
						w.remove(w.ids[3]) // not yet seen
						w.remove(w.ids[0]) // already seen
					}
				}
			}
			if !mutated {
				t.Fatalf("the walk ended after %d items, before the change was made", len(seen))
			}
			got := idsOf(seen)
			for id := range wantSeen {
				if !got[id] {
					t.Errorf("item %d was never listed", id)
				}
			}
			for id := range removed {
				if got[id] {
					t.Errorf("item %d was removed before its page and still listed", id)
				}
			}
			if injectedLow != 0 && got[injectedLow] {
				t.Errorf("item %d sorts before the cursor and was listed", injectedLow)
			}
		})
	}
}

func TestRule_api_40_PositionOnly(t *testing.T) {
	t.Run("scoped_caller_with_administrator_cursor", func(t *testing.T) {
		in := apitest.StartReal(t)
		adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
		prefix := in.Env.Unique("zz")
		scopeA := fixture.NewScope(t, in.Env, prefix+"-a")
		scopeB := fixture.NewScope(t, in.Env, prefix+"-b")
		start := cursor.Encode(cursor.Position{Name: prefix, ID: 1}, dbNow(t, in))

		t.Run("listIdentities", func(t *testing.T) {
			w := fixture.NewAgent(t, in.Env, fixture.WithName(prefix+"-a1"), fixture.WithScope(scopeA))
			a2 := fixture.NewAgent(t, in.Env, fixture.WithName(prefix+"-a2"), fixture.WithScope(scopeA))
			b1 := fixture.NewAgent(t, in.Env, fixture.WithName(prefix+"-b1"), fixture.WithScope(scopeB))
			u1 := fixture.NewAgent(t, in.Env, fixture.WithName(prefix+"-u1"))
			issued := mustList(t, in, "/v1/identities", adm, "limit=1&"+cursorQ(start))
			if len(issued.Items) != 1 || issued.NextCursor == nil {
				t.Fatalf("the administrator's page %+v", issued)
			}
			// the same cursor shows the administrator everything after it
			adminSees := idsOf(mustList(t, in, "/v1/identities", adm, "limit=200&"+cursorQ(*issued.NextCursor)).Items)
			for _, a := range []fixture.Agent{a2, b1, u1} {
				if !adminSees[a.ID] {
					t.Fatalf("precondition: the administrator's cursor does not reach %s", a.Name)
				}
			}
			got := mustList(t, in, "/v1/identities", w, "limit=200&"+cursorQ(*issued.NextCursor))
			seen := idsOf(got.Items)
			if !seen[a2.ID] || seen[b1.ID] || seen[u1.ID] {
				t.Fatalf("scoped caller with the administrator's cursor sees a2=%v b1=%v u1=%v, want true false false", seen[a2.ID], seen[b1.ID], seen[u1.ID])
			}
			for _, it := range got.Items {
				// access-30: a scoped agent listing identities sees exactly the
				// humans, the administrators and its own scope's agents.
				if !it.Admin && (it.Scope == nil || *it.Scope != scopeA) {
					t.Fatalf("scoped caller was shown %+v", it)
				}
			}

			issued = mustList(t, in, "/v1/identities", w, "limit=1&"+cursorQ(start))
			if len(issued.Items) != 1 || issued.NextCursor == nil {
				t.Fatalf("the scoped agent's page %+v", issued)
			}
			seen = idsOf(mustList(t, in, "/v1/identities", b1, "limit=200&"+cursorQ(*issued.NextCursor)).Items)
			if !seen[b1.ID] || seen[a2.ID] || seen[u1.ID] {
				t.Fatalf("scope B with scope A's cursor sees b1=%v a2=%v u1=%v, want true false false", seen[b1.ID], seen[a2.ID], seen[u1.ID])
			}
		})

		t.Run("listChannels", func(t *testing.T) {
			wa := fixture.NewAgent(t, in.Env, fixture.WithScope(scopeA))
			wb := fixture.NewAgent(t, in.Env, fixture.WithScope(scopeB))
			a1 := createChat(t, in, wa, prefix+"-a/c1")
			a2 := createChat(t, in, wa, prefix+"-a/c2")
			b1 := createChat(t, in, wb, prefix+"-b/c1")
			visible := idsOf(walkAll(t, in, kases()[1], wa, 200))
			if !visible[a1] || !visible[a2] || visible[b1] {
				t.Fatalf("precondition: the scoped caller sees a1=%v a2=%v b1=%v", visible[a1], visible[a2], visible[b1])
			}
			issued := mustList(t, in, "/v1/channels", adm, "limit=1&"+cursorQ(start))
			if len(issued.Items) != 1 || issued.NextCursor == nil {
				t.Fatalf("the administrator's page %+v", issued)
			}
			adminSees := idsOf(mustList(t, in, "/v1/channels", adm, "limit=200&scope="+fmt.Sprint(scopeB)+"&"+cursorQ(*issued.NextCursor)).Items)
			if !adminSees[b1] {
				t.Fatalf("precondition: the administrator's cursor does not reach the other scope's channel")
			}
			got := mustList(t, in, "/v1/channels", wa, "limit=200&"+cursorQ(*issued.NextCursor))
			for _, it := range got.Items {
				if !visible[it.ID] {
					t.Fatalf("scoped caller with the administrator's cursor was shown %+v", it)
				}
			}
			if seen := idsOf(got.Items); seen[b1] || !seen[a2] {
				t.Fatalf("scoped caller sees a2=%v b1=%v, want true false", seen[a2], seen[b1])
			}

			issued = mustList(t, in, "/v1/channels", wa, "limit=1&"+cursorQ(start))
			if len(issued.Items) != 1 || issued.NextCursor == nil {
				t.Fatalf("the scoped agent's page %+v", issued)
			}
			seen := idsOf(mustList(t, in, "/v1/channels", wb, "limit=200&"+cursorQ(*issued.NextCursor)).Items)
			if !seen[b1] || seen[a2] {
				t.Fatalf("scope B with scope A's cursor sees b1=%v a2=%v, want true false", seen[b1], seen[a2])
			}
		})

		t.Run("listEnrollmentTokens", func(t *testing.T) {
			w := fixture.NewAgent(t, in.Env, fixture.WithScope(scopeA))
			first, second := createToken(t, in, adm), createToken(t, in, adm)
			if second <= first {
				t.Fatalf("token ids %d then %d", first, second)
			}
			// The first token of a fresh database has id 1, and a cursor at id 0
			// is invalid, so start without a cursor in that case.
			q := "limit=1"
			if first > 1 {
				q += "&" + cursorQ(cursor.Encode(cursor.Position{ID: first - 1}, dbNow(t, in)))
			}
			issued := mustList(t, in, "/v1/enrollment-tokens", adm, q)
			if len(issued.Items) != 1 || issued.Items[0].ID != first || issued.NextCursor == nil {
				t.Fatalf("the administrator's page %+v", issued)
			}
			c := *issued.NextCursor
			status, raw := in.Do(t, "GET", "/v1/enrollment-tokens?limit=200&"+cursorQ(c), &w, nil)
			if code, _, _ := in.Problem(t, raw); status != 403 || code != "forbidden" {
				t.Fatalf("scoped non-administrator with an administrator's cursor: %d %s, want 403 forbidden", status, apitest.Redact(raw))
			}
		})
	})

	t.Run("kind_filter", func(t *testing.T) {
		in := apitest.StartReal(t)
		adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
		// scope name "aa..." sorts before an inbox name "dm/..."; "zz..." after.
		setup := func(prefix string) (scope int64) {
			scope = fixture.NewScope(t, in.Env, prefix)
			a := fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
			fixture.NewAgent(t, in.Env, fixture.WithScope(scope))
			createChat(t, in, a, prefix+"/c1")
			createChat(t, in, a, prefix+"/c2")
			return scope
		}
		onlyKind := func(t *testing.T, query, kind string, nonEmpty bool) {
			t.Helper()
			got := mustList(t, in, "/v1/channels", adm, query)
			if nonEmpty && len(got.Items) == 0 {
				t.Fatalf("precondition: %q gave no items", query)
			}
			for _, it := range got.Items {
				if it.Kind != kind {
					t.Fatalf("%q: shown %+v, want only kind %s", query, it, kind)
				}
			}
		}

		lo := setup(in.Env.Unique("aa"))
		issued := mustList(t, in, "/v1/channels", adm, fmt.Sprintf("limit=1&kind=chat&scope=%d", lo))
		if len(issued.Items) != 1 || issued.NextCursor == nil {
			t.Fatalf("the chat page %+v", issued)
		}
		onlyKind(t, fmt.Sprintf("limit=200&kind=inbox&scope=%d&%s", lo, cursorQ(*issued.NextCursor)), "inbox", true)
		onlyKind(t, "limit=200&kind=inbox&"+cursorQ(*issued.NextCursor), "inbox", true)

		hi := setup(in.Env.Unique("zz"))
		issued = mustList(t, in, "/v1/channels", adm, fmt.Sprintf("limit=1&kind=inbox&scope=%d", hi))
		if len(issued.Items) != 1 || issued.NextCursor == nil {
			t.Fatalf("the inbox page %+v", issued)
		}
		onlyKind(t, fmt.Sprintf("limit=200&kind=chat&scope=%d&%s", hi, cursorQ(*issued.NextCursor)), "chat", true)
		onlyKind(t, "limit=200&kind=chat&"+cursorQ(*issued.NextCursor), "chat", false)
	})

	// A cursor carries a position only: under another filter it gives that
	// filter's items after the position.
	t.Run("other_filters", func(t *testing.T) {
		in := apitest.StartReal(t)
		adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
		check := func(t *testing.T, k kase, prefix, issueQ, useQ string, present, absent int64) {
			t.Helper()
			start := cursor.Encode(cursor.Position{Name: prefix, ID: 1}, dbNow(t, in))
			issued := mustList(t, in, k.path, adm, "limit=1&"+issueQ+"&"+cursorQ(start))
			if len(issued.Items) != 1 || issued.NextCursor == nil {
				t.Fatalf("%q: the first page %+v", issueQ, issued)
			}
			var want []int64
			for _, it := range collect(t, in, k.path, adm, useQ) {
				if less(k, issued.Items[0], it) {
					want = append(want, it.ID)
				}
			}
			got := collect(t, in, k.path, adm, useQ+"&"+cursorQ(*issued.NextCursor))
			var ids []int64
			for _, it := range got {
				ids = append(ids, it.ID)
			}
			if !slices.Equal(ids, want) || !slices.Contains(ids, present) || slices.Contains(ids, absent) {
				t.Errorf("cursor of %q under %q: got %v, want %v, with %d and without %d", issueQ, useQ, ids, want, present, absent)
			}
		}

		t.Run("listIdentities", func(t *testing.T) {
			k, prefix := kases()[0], in.Env.Unique("zz")
			agent := func(n string) int64 { return fixture.NewAgent(t, in.Env, fixture.WithName(prefix+n)).ID }
			agent("-a")
			b := agent("-b")
			retire(t, in, b)
			c := storetest.SeedIdentity(t, in.Env, prefix+"-c", access.Human, false)
			d := agent("-d")
			check(t, k, prefix, "include_retired=true", "", d, b)
			check(t, k, prefix, "", "include_retired=true", b, 0)
			// kind=human is not implemented yet.
			check(t, k, prefix, "kind=agent", "", c, 0)
			check(t, k, prefix, "", "kind=agent", d, c)
		})

		t.Run("listChannels", func(t *testing.T) {
			k, lo := kases()[1], in.Env.Unique("zz")
			hi := lo + "z" // sorts after every name under lo
			scopeLo, scopeHi := fixture.NewScope(t, in.Env, lo), fixture.NewScope(t, in.Env, hi)
			a := fixture.NewAgent(t, in.Env, fixture.WithScope(scopeLo))
			b := fixture.NewAgent(t, in.Env, fixture.WithScope(scopeHi))
			createChat(t, in, a, lo+"/c1")
			lo2 := createChat(t, in, a, lo+"/c2")
			hi1 := createChat(t, in, b, hi+"/c1")
			check(t, k, lo, fmt.Sprintf("scope=%d", scopeLo), fmt.Sprintf("scope=%d", scopeHi), hi1, lo2)

			prefix := in.Env.Unique("zz")
			maker := fixture.NewAgent(t, in.Env)
			var chats [3]int64
			for i := range chats {
				chats[i] = createChat(t, in, maker, fmt.Sprintf("%s/c%d", prefix, i))
			}
			for _, id := range chats[:2] {
				if status, _ := in.Do(t, "PUT", fmt.Sprintf("/v1/channels/%d/subscription", id), &adm, nil); status != 200 {
					t.Fatalf("subscribe: status %d", status)
				}
			}
			check(t, k, prefix, "subscribed=true", "subscribed=false", chats[2], chats[1])
			check(t, k, prefix, "", "subscribed=true", chats[1], chats[2])
		})
	})

	t.Run("cursor_of_another_list", func(t *testing.T) {
		in := apitest.StartReal(t)
		adm := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
		ks := kases()
		worlds := make([]*world, len(ks))
		issued := make([]string, len(ks))
		for i, k := range ks {
			if k.name == "listChannels" {
				// Its names sort after every identity name of the first world,
				// so that world's cursor has channels after it.
				worlds[i] = buildChannelsIn(t, in, worlds[0].start.Name+"z", k.names)
			} else {
				worlds[i] = k.build(t, in, k.names)
			}
			q := "limit=1"
			if p := worlds[i].start; p != nil {
				q += "&" + cursorQ(cursor.Encode(*p, dbNow(t, in)))
			}
			pg := mustList(t, in, k.path, adm, q)
			if pg.NextCursor == nil {
				t.Fatalf("%s: no cursor to present elsewhere", k.name)
			}
			issued[i] = *pg.NextCursor
		}
		// An administrator, visible to the identity caller, that sorts after the
		// channel cursor.
		fixture.NewAgent(t, in.Env, fixture.WithName(in.Env.Unique("zzy")), fixture.WithAdmin())
		// Items no scoped caller may see, named to sort after every "zz_" name
		// the worlds use ("zzz" > "zz_"), so each name-bearing cursor is before them.
		fprefix := in.Env.Unique("zzz")
		foreign := fixture.NewAgent(t, in.Env, fixture.WithName(fprefix+"-f"), fixture.WithScope(fixture.NewScope(t, in.Env, fprefix)))
		foreignChat := createChat(t, in, foreign, fprefix+"/c1")
		foreignID := map[string]int64{"listIdentities": foreign.ID, "listChannels": foreignChat}
		for di, dst := range ks {
			visible := idsOf(walkAll(t, in, dst, worlds[di].caller, 200))
			for si, src := range ks {
				if si == di {
					continue
				}
				status, pg, raw := list(t, in, dst.path, worlds[di].caller, "limit=200&"+cursorQ(issued[si]))
				// The administrator with the same cursor must be shown items the
				// caller may not see, so an empty or unfiltered page cannot pass.
				// The token list has none (its caller is the administrator);
				// name-ordered lists refuse id-only token cursors and the
				// token list refuses name-bearing cursors.
				var hidden []int64
				if dst.name != "listEnrollmentTokens" {
					astatus, apg, araw := list(t, in, dst.path, adm, "limit=200&"+cursorQ(issued[si]))
					if astatus != status {
						t.Errorf("%s cursor on %s: administrator got %d, caller %d (%s)", src.name, dst.name, astatus, status, apitest.Redact(araw))
					}
					if status == 200 {
						for _, it := range apg.Items {
							if !visible[it.ID] {
								hidden = append(hidden, it.ID)
							}
						}
						if !slices.Contains(hidden, foreignID[dst.name]) {
							t.Errorf("%s cursor on %s: precondition: the administrator is not shown the foreign item %d", src.name, dst.name, foreignID[dst.name])
						}
					}
				}
				if dst.name == "listEnrollmentTokens" && status != 400 {
					t.Errorf("%s cursor on %s: status %d %s, want 400 validation", src.name, dst.name, status, apitest.Redact(raw))
				}
				switch status {
				case 400:
					reasons := validationReasons(t, in, status, raw, "cursor")
					if dst.name == "listEnrollmentTokens" && !slices.Equal(reasons, []string{"invalid"}) {
						t.Errorf("%s cursor on %s: reasons %v, want [invalid]", src.name, dst.name, reasons)
					} else if slices.Contains(reasons, "cursor_expired") {
						t.Errorf("%s cursor on %s: expired reason for a fresh cursor", src.name, dst.name)
					}
				case 200:
					// An empty page would pass the check below.
					if len(pg.Items) == 0 {
						t.Errorf("%s cursor on %s: an empty page", src.name, dst.name)
					}
					for _, it := range pg.Items {
						if !visible[it.ID] || slices.Contains(hidden, it.ID) {
							t.Errorf("%s cursor on %s: shown %+v the caller may not see", src.name, dst.name, it)
						}
					}
				default:
					t.Errorf("%s cursor on %s: status %d %s, want validation or a page", src.name, dst.name, status, apitest.Redact(raw))
				}
			}
		}
		// a scoped non-administrator is refused the token list whatever the cursor
		for si, src := range ks[:2] {
			status, raw := in.Do(t, "GET", "/v1/enrollment-tokens?limit=200&"+cursorQ(issued[si]), &worlds[si].caller, nil)
			if code, _, _ := in.Problem(t, raw); status != 403 || code != "forbidden" {
				t.Errorf("%s cursor on the token list by a scoped caller: %d %s, want 403 forbidden", src.name, status, apitest.Redact(raw))
			}
		}
	})
}

func TestRule_api_40_Expired(t *testing.T) {
	for _, k := range kases() {
		t.Run(k.name, func(t *testing.T) {
			in := apitest.StartReal(t)
			w := k.build(t, in, k.names)
			pos := w.validPos(k)
			now := dbNow(t, in)

			old := cursor.Encode(pos, now.Add(-61*time.Minute))
			status, raw := in.Do(t, "GET", k.path+"?limit=1&"+cursorQ(old), &w.caller, nil)
			if reasons := validationReasons(t, in, status, raw, "cursor"); !slices.Equal(reasons, []string{"cursor_expired"}) {
				t.Fatalf("61 minute old cursor: reasons %v, want [cursor_expired]", reasons)
			}

			fresh := cursor.Encode(pos, now.Add(-59*time.Minute))
			pg := mustList(t, in, k.path, w.caller, "limit=1&"+cursorQ(fresh))
			if len(pg.Items) != 1 {
				t.Fatalf("59 minute old cursor: %d items, want 1", len(pg.Items))
			}
		})
	}
}

func TestRule_api_40_Invalid(t *testing.T) {
	for _, k := range kases() {
		t.Run(k.name, func(t *testing.T) {
			in := apitest.StartReal(t)
			w := k.build(t, in, k.names)
			pos := w.validPos(k)
			now := dbNow(t, in)

			junk := make([]byte, 40)
			if _, err := rand.Read(junk); err != nil {
				t.Fatal(err)
			}
			junk[0] = 0xA5 // not the version byte
			valid := cursor.Encode(pos, now)
			payload, err := base64.RawURLEncoding.DecodeString(valid)
			if err != nil {
				t.Fatal(err)
			}
			padded := base64.URLEncoding.EncodeToString(payload)
			if padded == valid {
				t.Fatalf("test setup: %q needs no padding", valid)
			}
			cases := map[string]string{
				"random_bytes":  base64.RawURLEncoding.EncodeToString(junk),
				"not_base64":    "not-a-cursor!",
				"padded":        padded,
				"2049_bytes":    strings.Repeat("A", 2049),
				"issued_future": cursor.Encode(pos, now.Add(5*time.Minute)),
			}
			for name, c := range cases {
				status, raw := in.Do(t, "GET", k.path+"?limit=1&"+cursorQ(c), &w.caller, nil)
				reasons := validationReasons(t, in, status, raw, "cursor")
				if slices.Contains(reasons, "cursor_expired") {
					t.Errorf("%s: reasons %v, want a reason other than cursor_expired", name, reasons)
				}
			}
			// the unmodified cursor is accepted, so each refusal is the form
			mustList(t, in, k.path, w.caller, "limit=1&"+cursorQ(valid))
		})
	}
}

func TestRule_api_41_Orders(t *testing.T) {
	for _, k := range kases() {
		t.Run(k.name, func(t *testing.T) {
			in := apitest.StartReal(t)
			w := k.build(t, in, k.names)
			// walkAll fails on any adjacent pair that is not in order (name
			// bytes then id, or id), over the whole list.
			all := walkAll(t, in, k, w.caller, 200)
			var mine []int64
			for _, it := range all {
				if slices.Contains(w.ids, it.ID) {
					mine = append(mine, it.ID)
				}
			}
			if !slices.Equal(mine, w.ids) {
				t.Fatalf("our items are listed as %v, want %v", mine, w.ids)
			}
			if k.byName {
				for i := 1; i < len(all); i++ {
					if all[i-1].Name > all[i].Name {
						t.Fatalf("%q before %q: not byte order", all[i-1].Name, all[i].Name)
					}
				}
			}
		})
	}
}

func TestRule_api_21_PageBounds(t *testing.T) {
	for _, k := range kases() {
		t.Run(k.name, func(t *testing.T) {
			in := apitest.StartReal(t)
			names := make([]string, 51)
			for i := range names {
				names[i] = fmt.Sprintf("p%02d", i)
			}
			w := k.build(t, in, names)

			// at least 51 items are listed, so the default page is full and has a successor
			pg := mustList(t, in, k.path, w.caller, "")
			if len(pg.Items) != 50 || pg.NextCursor == nil {
				t.Fatalf("no limit: %d items, cursor %v, want 50 and a cursor", len(pg.Items), pg.NextCursor != nil)
			}
			for _, limit := range []int{1, 200} {
				if got := mustList(t, in, k.path, w.caller, fmt.Sprintf("limit=%d", limit)); len(got.Items) < 1 || len(got.Items) > limit {
					t.Fatalf("limit=%d: %d items", limit, len(got.Items))
				}
			}
			if got := mustList(t, in, k.path, w.caller, "limit=200"); len(got.Items) < 51 {
				t.Fatalf("limit=200: %d items, want at least our 51", len(got.Items))
			}
			for _, limit := range []int{0, 201} {
				status, raw := in.Do(t, "GET", fmt.Sprintf("%s?limit=%d", k.path, limit), &w.caller, nil)
				validationReasons(t, in, status, raw, "limit")
			}
		})
	}
}
