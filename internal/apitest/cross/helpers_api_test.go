//go:build apitest

package cross

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/api"
	"github.com/ericfitz/agentmesh/internal/apitest"
	"github.com/ericfitz/agentmesh/internal/store/channels"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/fixture"
	"github.com/ericfitz/agentmesh/internal/store/schema"
)

// Independent targets keep each write in the sweep from affecting another.
func sweepWrites(t *testing.T, in *apitest.Instance, admin, person fixture.Agent) map[string]accessRequest {
	t.Helper()
	scope := fixture.NewScope(t, in.Env, in.Env.Unique("scope"))
	reqs := adminRequests(in, fixture.NewAgent(t, in.Env).ID, createToken(t, in, admin), scope)
	delete(reqs, "listEnrollmentTokens")
	delete(reqs, "listScopes")
	// Each scope write has its own scope; only a done one can be retired.
	reqs["markScopeDone"] = adminRequests(in, 0, 0, fixture.NewScope(t, in.Env, in.Env.Unique("ending")))["markScopeDone"]
	ended := adminRequests(in, 0, 0, fixture.NewScope(t, in.Env, in.Env.Unique("ended")))
	if st, _ := ended["markScopeDone"].do(t, in, &admin); st != 200 {
		t.Fatalf("scope setup HTTP %d", st)
	}
	reqs["retireScope"] = ended["retireScope"]
	reqs["retireIdentity"] = adminRequests(in, fixture.NewAgent(t, in.Env).ID, 0, scope)["retireIdentity"]
	reqs["createChannel"] = accessRequest{"POST", "/v1/channels", map[string]any{
		"name": "general/" + in.Env.Unique("empty"), "kind": "chat", "acl": []any{},
	}}
	ch := channelRequests(fixture.NewChannel(t, in.Env, admin))
	reqs["sendMessage"] = ch["sendMessage"]
	for _, id := range []string{"changeAcl", "renameChannel", "deleteChannel", "setChannelCatchupBound", "setChannelRetention"} {
		reqs[id] = managementRequests(fixture.NewChannel(t, in.Env, admin))[id]
	}
	var sent api.SendResult
	if st := in.JSON(t, "POST", ch["sendMessage"].path, &admin, ch["sendMessage"].body, &sent); st != 201 {
		t.Fatalf("message setup HTTP %d", st)
	}
	reqs["redactMessage"] = accessRequest{"POST", fmt.Sprintf("%s/%d/redact", ch["sendMessage"].path, sent.Seq), nil}
	reqs["subscribe"] = ch["subscribe"]
	sub := channelRequests(fixture.NewChannel(t, in.Env, admin))["subscribe"]
	if st, _ := sub.do(t, in, &admin); st != 200 {
		t.Fatalf("subscription setup HTTP %d", st)
	}
	reqs["unsubscribe"] = accessRequest{"DELETE", sub.path, nil}
	// One task per write: a claim needs a pending task, a release a claimed one.
	list := fixture.NewTaskList(t, in.Env, admin)
	task := func() int64 {
		var made api.RevisionReceipt
		if st := in.JSON(t, "POST", taskRequests(list, 0)["createTask"].path, &admin, map[string]string{"subject": "sweep"}, &made); st != 201 {
			t.Fatalf("task setup HTTP %d", st)
		}
		return made.Id
	}
	claimed := task()
	if st, _ := taskRequests(list, claimed)["claimTask"].do(t, in, &admin); st != 200 {
		t.Fatalf("claim setup HTTP %d", st)
	}
	reqs["createTask"] = taskRequests(list, 0)["createTask"]
	reqs["updateTask"] = taskRequests(list, task())["updateTask"]
	reqs["claimTask"] = taskRequests(list, task())["claimTask"]
	reqs["releaseTask"] = taskRequests(list, claimed)["releaseTask"]
	reqs["deferTask"] = taskRequests(list, task())["deferTask"]
	reqs["undeferTask"] = taskRequests(list, task())["undeferTask"]
	reqs["deleteTask"] = taskRequests(list, task())["deleteTask"]
	notes := fixture.NewMemoryChannel(t, in.Env, admin)
	memory := func() int64 { return newMemory(t, in, admin, notes) }
	reqs["createMemory"] = memoryRequests(notes, 0)["createMemory"]
	reqs["editMemory"] = memoryRequests(notes, memory())["editMemory"]
	reqs["deleteMemory"] = memoryRequests(notes, memory())["deleteMemory"]
	feedback := func(memory int64, verdict string) accessRequest {
		return accessRequest{"POST", "/v1/memories/feedback", map[string]any{"feedback": []any{map[string]any{"memory": memory, "verdict": verdict}}}}
	}
	reqs["memoryFeedback"] = feedback(memory(), "used")
	// restore and clear need a human (memory-42): the person's own channel.
	grants := func(id int64) access.Entry {
		e, err := channels.CreationEntry(id, "", []string{"read", "write"})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	marked := fixture.NewMemoryChannel(t, in.Env, admin, grants(admin.ID), grants(person.ID))
	wrong, old := newMemory(t, in, admin, marked), newMemory(t, in, admin, marked)
	if st, _ := feedback(wrong, "incorrect").do(t, in, &admin); st != 200 {
		t.Fatalf("flag setup HTTP %d", st)
	}
	reqs["clearMemoryFlag"] = memoryRequests(marked, wrong)["clearMemoryFlag"]
	d := in.Env.DB.Dialect()
	if _, err := in.Env.Owner.ExecContext(t.Context(), "UPDATE memories SET pruned = "+d.Placeholder(1)+" WHERE id = "+d.Placeholder(2), d.Bool(true), old); err != nil { //nolint:gosec // dialect placeholders only
		t.Fatal(err)
	}
	reqs["restoreMemory"] = memoryRequests(marked, old)["restoreMemory"]
	return reqs
}

// needsHuman says that only a human may do the operation (memory-42).
func needsHuman(id string) bool { return id == "restoreMemory" || id == "clearMemoryFlag" }

func newMemory(t *testing.T, in *apitest.Instance, a fixture.Agent, channel int64) int64 {
	t.Helper()
	var made api.RevisionReceipt
	if st := in.JSON(t, "POST", memoryRequests(channel, 0)["createMemory"].path, &a, map[string]string{"content": "sweep"}, &made); st != 201 {
		t.Fatalf("memory setup HTTP %d", st)
	}
	return made.Id
}

func rowHashes(t *testing.T, in *apitest.Instance, table string) map[[32]byte]int {
	t.Helper()
	//nolint:gosec // Names come only from the embedded migrations and fixed applier tables.
	rows, err := in.Env.Owner.QueryContext(t.Context(), "SELECT * FROM "+table)
	if err != nil {
		t.Fatalf("cannot read %s", table)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("cannot read %s columns", table)
	}
	values := make([]any, len(cols))
	dest := make([]any, len(cols))
	for i := range values {
		dest[i] = &values[i]
	}
	out := make(map[[32]byte]int)
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			t.Fatalf("cannot scan %s", table)
		}
		// JSON encodes []byte as base64 and SQL NULL as null.
		for i, v := range values {
			if stamp, ok := v.(time.Time); ok {
				values[i] = stamp.UTC()
			}
		}
		row, err := json.Marshal(values)
		if err != nil {
			t.Fatalf("cannot encode %s", table)
		}
		out[sha256.Sum256(row)]++
	}
	if rows.Err() != nil {
		t.Fatalf("incomplete read of %s", table)
	}
	return out
}

func snapshotTables(t *testing.T, in *apitest.Instance) map[string]map[[32]byte]int {
	t.Helper()
	files, err := schema.Load(in.Env.Engine)
	if err != nil {
		t.Fatal(err)
	}
	tables := []string{"schema_version", "schema_progress", "schema_lease"}
	for _, file := range files {
		for _, st := range file.Statements {
			if st.Kind == dialect.KindTable {
				tables = append(tables, st.Object.Table)
			}
		}
	}
	out := make(map[string]map[[32]byte]int)
	for _, table := range tables {
		out[table] = rowHashes(t, in, table)
	}
	return out
}

func registerForExchange(t *testing.T, in *apitest.Instance) api.ClientRegistration {
	t.Helper()
	var c api.ClientRegistration
	st := in.JSON(t, "POST", "/oauth/register", nil, map[string]string{"client_name": in.Env.Unique("exchange")}, &c)
	if st != 201 || c.ClientId == "" || c.ClientSecret == nil || *c.ClientSecret == "" {
		t.Fatalf("client setup HTTP %d", st)
	}
	return c
}
