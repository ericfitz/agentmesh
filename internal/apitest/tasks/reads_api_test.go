//go:build apitest

package tasks

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/config"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/hook"
)

func get(t *testing.T, in *apitest.Instance, a fixture.Agent, path string) obj {
	t.Helper()
	return apitest.Call(t, in, a, 200, "GET", path, nil)
}

func items(o obj) []obj {
	list, _ := o["items"].([]any)
	out := make([]obj, len(list))
	for i, v := range list {
		out[i], _ = v.(obj)
	}
	return out
}

// pages follows next_cursor and returns the items of every page.
func pages(t *testing.T, in *apitest.Instance, a fixture.Agent, path string, limit int) (all []obj, n int) {
	t.Helper()
	query := "?limit=" + strconv.Itoa(limit)
	for {
		page := get(t, in, a, path+query)
		all, n = append(all, items(page)...), n+1
		next, ok := page["next_cursor"].(string)
		if !ok {
			return all, n
		}
		if len(items(page)) != limit {
			t.Fatalf("page %d of %s holds %d items and a cursor", n, path, len(items(page)))
		}
		query = "?limit=" + strconv.Itoa(limit) + "&cursor=" + next
	}
}

func ids(list []obj) []int64 {
	out := make([]int64, len(list))
	for i, o := range list {
		out[i] = id(o)
	}
	return out
}

// expireLease moves a task's lease into the past.
func expireLease(t *testing.T, in *apitest.Instance, task int64) {
	t.Helper()
	d := in.Env.DB.Dialect()
	stmt := "UPDATE tasks SET leased_until = " + d.NowPlusMillis(d.Placeholder(1)) + " WHERE id = " + d.Placeholder(2) //nolint:gosec // dialect text only
	if _, err := in.Env.Owner.ExecContext(t.Context(), stmt, int64(-1000), task); err != nil {
		t.Fatal(err)
	}
}

func TestRule_task_42_65_Reads(t *testing.T) {
	in, a, list := setup(t)
	task := id(create(t, in, a, list, obj{"subject": "x", "description": "d"}))
	other := id(create(t, in, a, list, obj{"subject": "y"}))
	patch(t, in, a, list, task, obj{"subject": "x2"})
	var made []int64
	for i := range 5 {
		made = append(made, id(create(t, in, a, list, obj{"subject": strconv.Itoa(i), "comment": true, "parent": task})))
	}

	one := get(t, in, a, taskURL(list, task))
	if id(one) != task || one["comment"] != false || one["comment_count"] != float64(5) || one["subject"] != "x2" ||
		one["description"] != "d" || one["depth"] != float64(1) || one["ready"] != true || one["blocked"] != false {
		t.Errorf("getTask %v", one)
	}
	// A comment has revisions like a task (task-63), though getTask refuses it.
	if h := items(get(t, in, a, taskURL(list, made[0])+"/history")); len(h) != 1 || h[0]["comment"] != true || h[0]["parent"] != float64(task) {
		t.Errorf("history of a comment %v", h)
	}
	all, n := pages(t, in, a, tasksURL(list), 1)
	if !slices.Equal(ids(all), []int64{task, other}) || n != 2 || all[0]["comment_count"] != float64(5) || all[1]["comment_count"] != float64(0) {
		t.Errorf("listTasks in %d pages %v", n, all)
	}
	if page := get(t, in, a, tasksURL(list)); len(page) != 2 || page["deferred_left_out"] != float64(0) {
		t.Errorf("listTasks page members %v, want items and deferred_left_out", page)
	}
	comments, n := pages(t, in, a, taskURL(list, task)+"/comments", 2)
	if !slices.Equal(ids(comments), made) || n != 3 {
		t.Errorf("comments in %d pages %v, want %v", n, ids(comments), made)
	}
	history, _ := pages(t, in, a, taskURL(list, task)+"/history", 1)
	if len(history) != 2 || revision(history[0]) != 2 || revision(history[1]) != 1 || history[1]["subject"] != "x" {
		t.Fatalf("history %v", history)
	}
	for _, h := range history {
		for _, m := range []string{"ready", "blocked", "depth", "comment_count"} {
			if _, ok := h[m]; ok {
				t.Errorf("history carries %s", m)
			}
		}
	}

	// A comment is not a task with comments, and every unknown id is one answer.
	elsewhere := fixture.NewTaskList(t, in.Env, a)
	far := id(create(t, in, a, elsewhere, obj{"subject": "far"}))
	create(t, in, a, elsewhere, obj{"subject": "far2"})
	farComment := id(create(t, in, a, elsewhere, obj{"subject": "c", "comment": true, "parent": far}))
	create(t, in, a, elsewhere, obj{"subject": "c2", "comment": true, "parent": far})
	first := refused(t, in, a, 404, "not_found", "", "GET", taskURL(list, made[0])+"/comments", nil)
	if raw := refused(t, in, a, 404, "not_found", "", "GET", taskURL(list, made[0]), nil); !bytes.Equal(first, raw) {
		t.Error("getTask of a comment: the not_found differs")
	}
	for _, unknown := range []int64{far, farComment, absent} {
		for _, suffix := range []string{"", "/comments", "/history"} {
			raw := refused(t, in, a, 404, "not_found", "", "GET", taskURL(list, unknown)+suffix, nil)
			if !bytes.Equal(first, raw) {
				t.Errorf("task %d%s: the not_found differs", unknown, suffix)
			}
		}
	}

	hidden := fixture.NewTaskList(t, in.Env, fixture.NewAgent(t, in.Env), []access.Entry{}...)
	if raw := refused(t, in, a, 404, "not_found", "", "GET", taskURL(hidden, task), nil); !bytes.Equal(first, raw) {
		t.Error("a hidden list: the not_found differs")
	}

	// A cursor of another list, or no cursor at all.
	cursorOf := func(path string) string {
		c, _ := get(t, in, a, path+"?limit=1")["next_cursor"].(string)
		if c == "" {
			t.Fatalf("no cursor from %s", path)
		}
		return c
	}
	tasksCursor := cursorOf(tasksURL(elsewhere))
	for _, path := range []string{
		tasksURL(list) + "?cursor=" + tasksCursor,
		taskURL(list, task) + "/comments?cursor=" + cursorOf(taskURL(elsewhere, far)+"/comments"),
		taskURL(list, task) + "/history?cursor=" + tasksCursor,
		tasksURL(list) + "?cursor=nonsense",
	} {
		refused(t, in, a, 400, "validation", "cursor", "GET", path, nil)
	}
	for _, path := range []string{tasksURL(list), taskURL(list, task) + "/comments", taskURL(list, task) + "/history"} {
		refused(t, in, a, 400, "validation", "limit", "GET", path+"?limit=201", nil)
	}
}

func TestRule_task_18_access_Reads(t *testing.T) {
	in, a, _ := setup(t)
	writer, stranger := fixture.NewAgent(t, in.Env), fixture.NewAgent(t, in.Env)
	list := fixture.NewTaskList(t, in.Env, a, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, writer, "write"))
	task := id(create(t, in, a, list, obj{"subject": "x"}))
	claim(t, in, a, list, task)
	patch(t, in, a, list, task, obj{"leased_until": time.Now().Add(time.Hour).UTC().Format("2006-01-02T15:04:05.000Z")})
	expireLease(t, in, task)
	messages := messageCount(t, in, list)
	chat := fixture.NewChannel(t, in.Env, a)
	suffixes := []string{"", "/comments", "/history"}
	paths := func(list int64) []string {
		out := []string{tasksURL(list)}
		for _, s := range suffixes {
			out = append(out, taskURL(list, task)+s)
		}
		return out
	}
	for _, path := range paths(list) {
		refused(t, in, writer, 403, "forbidden", "", "GET", path, nil)
		refused(t, in, stranger, 404, "not_found", "", "GET", path, nil)
	}
	for _, path := range paths(chat) {
		refused(t, in, a, 400, "validation", "channel_id", "GET", path, nil)
	}
	// None of the refused reads reclaimed the due task.
	if got := messageCount(t, in, list); got != messages {
		t.Errorf("refused reads added %d messages", got-messages)
	}
}

func TestRule_task_16_identity_71(t *testing.T) {
	in, a, _ := setup(t)
	b := fixture.NewAgent(t, in.Env)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	list := fixture.NewTaskList(t, in.Env, a, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, b, "read", "write"))
	claimed := id(create(t, in, a, list, obj{"subject": "claimed"}))
	assigned := id(create(t, in, a, list, obj{"subject": "assigned"}))
	claim(t, in, b, list, claimed)
	patch(t, in, a, list, assigned, obj{"owner": b.ID})
	before := messageCount(t, in, list)
	retire := func(who fixture.Agent) {
		t.Helper()
		apitest.Call(t, in, admin, 200, "POST", fmt.Sprintf("/v1/identities/%d/retire", who.ID), nil)
	}
	retire(b)
	if got := messageCount(t, in, list); got != before {
		t.Fatalf("retirement added %d messages", got-before)
	}
	got := items(get(t, in, a, tasksURL(list)))
	if len(got) != 2 || got[0]["status"] != "pending" || got[0]["owner"] != nil || got[0]["reclaimed_from"] != float64(b.ID) ||
		got[1]["owner"] != nil || got[1]["reclaimed_from"] != nil {
		t.Fatalf("after retirement %v", got)
	}
	history := items(get(t, in, a, fmt.Sprintf("/v1/channels/%d/messages?limit=2", list)))
	server := float64(apitest.Count(t, in, "SELECT id FROM identities WHERE kind = 'server'"))
	if len(history) != 2 || messageCount(t, in, list) != before+2 {
		t.Fatalf("reclaim messages %v", history)
	}
	for _, m := range history {
		if m["type"] != "task" || m["sender"] != server || m["sender_kind"] != "server" || m["session"] != nil {
			t.Errorf("reclaim message %v", m)
		}
	}
	get(t, in, a, tasksURL(list))
	if messageCount(t, in, list) != before+2 {
		t.Error("a second read added a message")
	}

	// An assignment that passed its owner check commits after the retirement,
	// and the next read clears it.
	c := fixture.NewAgent(t, in.Env)
	reached, release := hook.Pause(t, "tasks.write.locked")
	done := make(chan int, 1)
	go func() {
		status, _, err := in.TryDo(t.Context(), "PATCH", taskURL(list, assigned), &a, obj{"owner": c.ID})
		if err != nil {
			status = 0
		}
		done <- status
	}()
	select {
	case <-reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the assignment did not reach the lock")
	}
	retire(c)
	release()
	if status := <-done; status != 200 {
		t.Fatalf("assignment HTTP %d", status)
	}
	if got := get(t, in, a, taskURL(list, assigned)); got["owner"] != nil || got["status"] != "pending" {
		t.Errorf("after a racing retirement %v", got)
	}
}

func TestRule_api_30_TaskReads(t *testing.T) {
	in, a, list := setup(t, func(c *config.Config) { c.DBMaxOpenConns = 4; c.DBMaxIdleConns = 4 })
	task := id(create(t, in, a, list, obj{"subject": "x"}))
	hold := func(point string) func() {
		reached, release := hook.Pause(t, point)
		done := make(chan int, 1)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		go func() {
			defer cancel()
			status, _, err := in.TryDo(ctx, "GET", taskURL(list, task), &a, nil)
			if err != nil {
				status = 0
			}
			done <- status
		}()
		select {
		case <-reached:
		case status := <-done:
			t.Fatalf("getTask returned HTTP %d before %s", status, point)
		case <-ctx.Done():
			t.Fatal("getTask never reached " + point)
		}
		return func() {
			release()
			if status := <-done; status != http.StatusOK {
				t.Errorf("held getTask at %s: HTTP %d", point, status)
			}
		}
	}
	first := hold("tasks.get.before_read")
	second := hold("tasks.get.after_read")
	for _, path := range []string{taskURL(list, task), tasksURL(list), taskURL(list, task) + "/comments", taskURL(list, task) + "/history"} {
		raw := refused(t, in, a, 429, "rate_limited", "", "GET", path, nil)
		if _, retry, _ := in.Problem(t, raw); !retry {
			t.Errorf("%s: not retryable", path)
		}
	}
	first()
	second()
}

// #255: a task read that waited on reclaim re-checks channel access before
// returning tasks.
func TestTaskRead_RevokedDuringSweep(t *testing.T) {
	in, a, list := setup(t)
	admin := fixture.NewAgent(t, in.Env, fixture.WithAdmin())
	worker := fixture.NewAgent(t, in.Env)
	setACL(t, in, list, apitest.Grant(t, a, "read", "write"), apitest.Grant(t, worker, "read", "write"))
	task := id(create(t, in, a, list, obj{"subject": "due"}))
	claim(t, in, worker, list, task)
	apitest.Call(t, in, admin, 200, "POST", fmt.Sprintf("/v1/identities/%d/retire", worker.ID), nil)

	answer := in.Held(t, a, "tasks.sweep.locked", "GET", taskURL(list, task), nil)
	// Revoke a's read permission (keep write = 2) while the sweep holds the
	// channel lock so the read must re-authorize after currentForRead.
	p := in.Env.DB.Dialect().Placeholder
	if _, err := in.Env.Owner.ExecContext(t.Context(),
		"UPDATE acl_identities SET permissions = "+p(1)+" WHERE channel_id = "+p(2)+" AND identity_id = "+p(3), //nolint:gosec // dialect placeholders only
		int64(access.Write), list, a.ID); err != nil {
		t.Fatal(err)
	}
	raw := answer(403)
	if code, _, _ := in.Problem(t, raw); code != "forbidden" {
		t.Fatalf("code %q, want forbidden: %s", code, apitest.Redact(raw))
	}
}
