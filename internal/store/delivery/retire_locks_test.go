package delivery_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"strings"
	"testing"
)

func TestSessionLock_RecognizesSites(t *testing.T) {
	const src = `package p
var sql="INSERT "+"INTO sessions (id) VALUES ("+bind(1)+")"
func save(){_=d.Upsert("sessions",nil,nil)}
func lapse(){_="update app.\"sessions\" set closed_at=NULL"}
func remove(){_="delete from sessions where id="+bind(1)}
func expire(){_="DELETE sessions WHERE id="+bind(1)}
func replace(){_="merge into sessions"}
func truncateRows(){_="TRUNCATE TABLE app.sessions"}
func literal(){_="select * from sessions for no key update"}
func suffix(){_,wait,_,_:=d.ForUpdate(t);_="SELECT s.id FROM "+ "sessions s WHERE id = "+bind(1)+wait}
func joined(){_="select * from identities i join sessions s on s.identity_id=i.id for update wait 5"}
func none(){_="update sessions_archive set id=2";_="select * from sessions s"}
func anotherTable(){_="SELECT * FROM identities FOR UPDATE"}
func passedClause(clause string){_="SELECT id FROM sessions"+clause}
func tableName(){const table="sessions";_="DELETE FROM "+table}
func reviewMixed(){_="select s.id from sessions s";_="select id from identities for update"}
`
	file, err := parser.ParseFile(token.NewFileSet(), "synthetic.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := "package,save,lapse,remove,expire,replace,truncateRows,literal,suffix,joined,none.read,passedClause.read,tableName,reviewMixed"
	if got := strings.Join(sessionLockSites(file), ","); got != want {
		t.Fatalf("session writers and lockers %s, want %s", got, want)
	}
}

// A session lock without the corresponding identity lock can stall
// retirement. Review each new site, including maintenance. A ForUpdate
// suffix may be appended to SQL separately, so include every sessions
// read in a function that can acquire a row lock.
const sessionTable = `(?:[\w"]+\.)?"?sessions\b`
const sessionMutation = `(?i)\b(?:(?:insert|merge)\s+into|update|delete(?:\s+from)?|truncate(?:\s+table)?|lock\s+table)\s+(?:only\s+)?` + sessionTable

var (
	sessionChange = regexp.MustCompile(sessionMutation + `|^\s*` + sessionTable + `"?\s*$`)
	sessionLock   = regexp.MustCompile(sessionChange.String() + `|\b(?:from|join)\s+(?:only\s+)?` + sessionTable)
	rowLock       = regexp.MustCompile(`(?i)\bfor\s+(?:(?:no\s+key\s+)?update|(?:key\s+)?share)\b`)
)

func sessionLockSites(file *ast.File) []string {
	var sites []string
	for _, decl := range file.Decls {
		operation := sessionChange
		ast.Inspect(decl, func(node ast.Node) bool {
			switch v := node.(type) {
			case *ast.SelectorExpr:
				if v.Sel.Name == "ForUpdate" {
					operation = sessionLock
				}
			case *ast.BasicLit, *ast.BinaryExpr:
				if rowLock.MatchString(writeSQL(node.(ast.Expr))) {
					operation = sessionLock
				}
			}
			return operation != sessionLock
		})
		part := &ast.File{Decls: []ast.Decl{decl}}
		hits := writeSites(part, "sessions", operation)
		sites = append(sites, hits...)
		// A helper may append a lock suffix received from its caller. Make
		// every new reference visible even without a local ForUpdate call.
		if operation == sessionChange {
			all := writeSites(part, "sessions", sessionLock)
			for _, name := range all[len(hits):] {
				sites = append(sites, name+".read")
			}
		}
	}
	return sites
}

func TestSessionLock_ReviewedSites(t *testing.T) {
	checkSQLSites(t, "session writes and locks", sessionLockSites, map[string]int{
		"store/delivery/sessions.go:Open":           1, // OpenSession has locked the caller.
		"store/delivery/sessions.go:rotate":         1, // Open's resume path.
		"store/delivery/sessions.go:renew":          1, // LockLive before the conditional update.
		"store/delivery/sessions.go:endSessions":    1, // Close and OnRetire require the identity lock.
		"store/delivery/receive.go:lockBatch":       1, // Receive require the caller lock.
		"store/delivery/receive.go:saveBatch":       1, // Same transaction as lockBatch.
		"store/fixture/fixture.go:MoveSessionLease": 1, // Test schema owner, never in the server.

		// Ordinary reads. Replacing one with a writer or adding a lock
		// in its function must also change this inventory.
		"store/delivery/sessions.go:opened.read":         1,
		"store/delivery/sessions.go:displayName.read":    1,
		"store/delivery/sessions.go:readSession.read":    1,
		"store/delivery/sessions.go:CheckSession.read":   1,
		"store/delivery/sessions.go:endSessions.read":    1,
		"store/delivery/subscriptions.go:Subscribe.read": 1,
		"store/identities/list.go:List.read":             1,
		"store/identities/list.go:Describe.read":         1,
		"store/fixture/fixture.go:ReadSessionLease.read": 1,
	})
}
