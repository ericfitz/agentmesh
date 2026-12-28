// Package schema holds the product schema files, one directory per engine,
// and loads them. A file is a list of statements; each starts with one
// header line, "-- +stmt <kind> <object>", runs to the next header and has no
// trailing semicolon. ${RUNTIME_ROLE} is the only substitution, made by the
// applier.
package schema

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// RoleToken is the one substitution a statement may hold: the runtime role.
const RoleToken = "${RUNTIME_ROLE}" //nolint:gosec // a placeholder name, not a credential

const headerPrefix = "-- +stmt"

// Statement is one statement of a file. Index counts from 1 in the file.
type Statement struct {
	Index  int
	Kind   dialect.Kind
	Object dialect.Object
	SQL    string
}

// File is one schema file. Checksum is the hex SHA-256 of its bytes.
type File struct {
	Version  int
	Name     string
	Checksum string

	Statements []Statement

	lines []int // each statement's header line
}

//go:embed postgres/*.sql oracle/*.sql
var files embed.FS

var engines = []dialect.Engine{dialect.Postgres, dialect.Oracle}

// Load returns engine e's product schema files in version order.
func Load(e dialect.Engine) ([]File, error) { return LoadFS(files, e) }

// Version is the product schema's version: its last file's.
func Version() int {
	loaded, err := Load(dialect.Postgres)
	if err != nil || len(loaded) == 0 {
		panic(fmt.Sprintf("schema: the embedded files do not load: %v", err))
	}
	return loaded[len(loaded)-1].Version
}

var fileName = regexp.MustCompile(`^([0-9]{4})_[a-z0-9_]+\.sql$`)

// LoadFS loads the files under fsys's postgres/ and oracle/ directories,
// checks both engines (the same file names and, statement by statement, the
// same header sequence) and returns engine e's in version order.
//
// Its input is trusted, committed files. It is not a SQL parser: its checks
// (printable ASCII only, no ';', no header-like comment inside a body, a
// fixed grant form, ${RUNTIME_ROLE} only in a grant) keep a mistake in a file
// from hiding a second statement or a header, not an attacker out. A
// carriage return is outside printable ASCII, so a CRLF file is refused.
func LoadFS(fsys fs.FS, e dialect.Engine) ([]File, error) {
	if !e.Valid() {
		return nil, fmt.Errorf("schema: unknown engine %q", e)
	}
	byEngine := map[dialect.Engine][]File{}
	for _, eng := range engines {
		loaded, err := loadDir(fsys, eng)
		if err != nil {
			return nil, err
		}
		byEngine[eng] = loaded
	}
	pg, ora := byEngine[dialect.Postgres], byEngine[dialect.Oracle]
	for i := range max(len(pg), len(ora)) {
		switch {
		case i >= len(ora):
			return nil, fileErr(dialect.Postgres, pg[i].Name, 1, "no oracle file of this version")
		case i >= len(pg):
			return nil, fileErr(dialect.Oracle, ora[i].Name, 1, "no postgres file of this version")
		case pg[i].Name != ora[i].Name:
			return nil, fileErr(dialect.Oracle, ora[i].Name, 1, "the postgres file of this version is "+pg[i].Name)
		}
		if err := sameHeaders(pg[i], ora[i]); err != nil {
			return nil, err
		}
	}
	return byEngine[e], nil
}

func sameHeaders(pg, ora File) error {
	for j := range max(len(pg.Statements), len(ora.Statements)) {
		if j >= len(pg.Statements) || j >= len(ora.Statements) ||
			pg.Statements[j].Kind != ora.Statements[j].Kind ||
			!reflect.DeepEqual(pg.Statements[j].Object, ora.Statements[j].Object) {
			line := 1
			if j < len(ora.Statements) {
				line = ora.lines[j]
			}
			return fileErr(dialect.Oracle, ora.Name, line, fmt.Sprintf("statement %d's header differs from the postgres file's", j+1))
		}
	}
	return nil
}

func fileErr(e dialect.Engine, name string, line int, msg string) error {
	return fmt.Errorf("schema: %s/%s:%d: %s", e, name, line, msg)
}

func loadDir(fsys fs.FS, e dialect.Engine) ([]File, error) {
	entries, err := fs.ReadDir(fsys, string(e))
	if err != nil {
		return nil, fmt.Errorf("schema: %s: %w", e, err)
	}
	var out []File
	for _, ent := range entries { // ReadDir sorts by name
		m := fileName.FindStringSubmatch(ent.Name())
		if m == nil || !ent.Type().IsRegular() {
			return nil, fileErr(e, ent.Name(), 1, "not a schema file name (NNNN_name.sql)")
		}
		v, _ := strconv.Atoi(m[1])
		if v != len(out)+1 {
			return nil, fileErr(e, ent.Name(), 1, fmt.Sprintf("version %d, want %d (no gaps, from 0001)", v, len(out)+1))
		}
		data, err := fs.ReadFile(fsys, string(e)+"/"+ent.Name())
		if err != nil {
			return nil, fmt.Errorf("schema: %s/%s: %w", e, ent.Name(), err)
		}
		f, err := parseFile(e, ent.Name(), data)
		if err != nil {
			return nil, err
		}
		f.Version = v
		out = append(out, f)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("schema: %s: no schema files", e)
	}
	return out, nil
}

// parseFile splits data into statements.
func parseFile(e dialect.Engine, name string, data []byte) (File, error) {
	sum := sha256.Sum256(data)
	f := File{Name: name, Checksum: hex.EncodeToString(sum[:])}
	var cur *Statement
	var body []string
	curLine := 0
	finish := func() error {
		if cur == nil {
			return nil
		}
		sql := strings.TrimSpace(strings.Join(body, "\n"))
		switch {
		case sql == "":
			return fileErr(e, name, curLine, "empty statement")
		case strings.Contains(strings.ReplaceAll(sql, RoleToken, ""), "${"):
			return fileErr(e, name, curLine, "the only substitution is "+RoleToken)
		case cur.Kind == dialect.KindGrant:
			if err := checkGrant(sql); err != nil {
				return fileErr(e, name, curLine, err.Error())
			}
		case strings.Contains(sql, RoleToken):
			return fileErr(e, name, curLine, RoleToken+" is allowed only in a grant")
		}
		cur.SQL = sql
		f.Statements = append(f.Statements, *cur)
		f.lines = append(f.lines, curLine)
		return nil
	}
	if line, ok := printable(data); !ok {
		return File{}, fileErr(e, name, line, "a byte outside printable ASCII, tab and newline")
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimRight(sc.Text(), " \t\r")
		if rest, ok := strings.CutPrefix(line, headerPrefix); ok && (rest == "" || rest[0] == ' ') {
			if err := finish(); err != nil {
				return File{}, err
			}
			s, err := parseHeader(strings.TrimSpace(rest))
			if err != nil {
				return File{}, fileErr(e, name, n, err.Error())
			}
			s.Index = len(f.Statements) + 1
			cur, body, curLine = &s, nil, n
			continue
		}
		if cur == nil {
			if line != "" {
				return File{}, fileErr(e, name, n, "text before the first header")
			}
			continue
		}
		if nearHeader.MatchString(line) {
			return File{}, fileErr(e, name, n, "a header-like comment inside a statement (headers start the line with \"-- +stmt \")")
		}
		if strings.Contains(line, ";") {
			return File{}, fileErr(e, name, n, "a ';' in a statement (one statement per header, no semicolon)")
		}
		body = append(body, line)
	}
	if err := sc.Err(); err != nil {
		return File{}, fileErr(e, name, n, err.Error())
	}
	if err := finish(); err != nil {
		return File{}, err
	}
	if len(f.Statements) == 0 {
		return File{}, fileErr(e, name, 1, "no statements")
	}
	return f, nil
}

var (
	identRE   = `[a-z][a-z0-9_]{0,29}`
	listRE    = `\(([^()]*)\)`
	ident     = regexp.MustCompile(`^` + identRE + `$`)
	tableCols = regexp.MustCompile(`^(` + identRE + `)` + listRE + `$`)
	dotted    = regexp.MustCompile(`^(` + identRE + `)\.(` + identRE + `)$`)
	stringT   = regexp.MustCompile(`^string\(([1-9][0-9]{0,3})\)$`)
	kindCols  = regexp.MustCompile(`^(primary-key|unique|check|foreign-key)` + listRE + `$`)
)

// parseHeader parses a header's text after "-- +stmt ".
func parseHeader(h string) (Statement, error) {
	f := strings.Fields(h)
	if len(f) == 0 {
		return Statement{}, errors.New("a header without a kind")
	}
	k := dialect.Kind(f[0])
	args := f[1:]
	s := Statement{Kind: k}
	want := func(n int) error {
		if len(args) != n {
			return fmt.Errorf("%s: %d fields after the kind, want %d", k, len(args), n)
		}
		return nil
	}
	o := &s.Object
	var err error
	switch k {
	case dialect.KindTable:
		if err = want(1); err == nil {
			o.Table, o.Columns, err = parseTableCols(args[0])
		}
	case dialect.KindColumn:
		if err = want(2); err == nil {
			if o.Table, o.Column, err = parseDotted(args[0]); err == nil {
				o.Type, err = parseType(args[1])
			}
		}
	case dialect.KindNotNull, dialect.KindNull, dialect.KindDropColumn:
		if err = want(1); err == nil {
			o.Table, o.Column, err = parseDotted(args[0])
		}
	case dialect.KindIndex:
		if len(args) == 3 && (args[2] == "unique" || args[2] == "text") {
			o.Unique, o.Text = args[2] == "unique", args[2] == "text"
			args = args[:2]
		}
		if err = want(2); err == nil {
			if o.Index, err = parseIdent(args[0]); err == nil {
				o.Table, o.Columns, err = parseTableCols(args[1])
			}
		}
	case dialect.KindConstraint:
		err = parseConstraint(o, args)
	case dialect.KindSeed, dialect.KindGrant:
		err = want(0)
	case dialect.KindDropTable:
		if err = want(1); err == nil {
			o.Table, err = parseTable(args[0])
		}
	case dialect.KindDropConstraint:
		if err = want(1); err == nil {
			o.Table, o.Constraint, err = parseDotted(args[0])
		}
	case dialect.KindDropIndex:
		if err = want(1); err == nil {
			o.Table, o.Index, err = parseDotted(args[0])
		}
	default:
		return Statement{}, fmt.Errorf("unknown kind %q", k)
	}
	if err != nil {
		return Statement{}, err
	}
	return s, nil
}

func parseConstraint(o *dialect.Object, args []string) error {
	if len(args) < 2 {
		return errors.New("constraint: want <table>.<constraint> <kind>(<column>,...)")
	}
	var err error
	if o.Table, o.Constraint, err = parseDotted(args[0]); err != nil {
		return err
	}
	m := kindCols.FindStringSubmatch(args[1])
	if m == nil {
		return fmt.Errorf("constraint: %q is not primary-key, unique, check or foreign-key with a column list", args[1])
	}
	o.ConstraintKind = m[1]
	if o.Columns, err = parseList(m[2]); err != nil {
		return err
	}
	if o.ConstraintKind == dialect.ForeignKey {
		if len(args) != 3 {
			return errors.New("constraint: a foreign key names its referenced <table>(<column>,...)")
		}
		if o.RefTable, o.RefColumns, err = parseTableCols(args[2]); err != nil {
			return err
		}
		if len(o.RefColumns) != len(o.Columns) {
			return errors.New("constraint: a foreign key's column lists differ in length")
		}
		return nil
	}
	if len(args) != 2 {
		return fmt.Errorf("constraint: text after %q", args[1])
	}
	return nil
}

func parseIdent(s string) (string, error) {
	if !ident.MatchString(s) {
		return "", fmt.Errorf("%q is not an object name (%s)", s, ident)
	}
	if reserved[s] {
		return "", fmt.Errorf("%q is a reserved word of Oracle or Postgres", s)
	}
	return s, nil
}

// nearHeader is a body line that looks like a header: "--", optional spaces
// and "+stmt", after any indentation, in any letter case and with any spaces
// between "+" and "stmt" ("-- +STMT", "-- + stmt").
var nearHeader = regexp.MustCompile(`(?i)^\s*--\s*\+\s*stmt`)

var grantForm = regexp.MustCompile(`^GRANT ((?:SELECT|INSERT|UPDATE|DELETE)(?:, (?:SELECT|INSERT|UPDATE|DELETE))*) ON ([a-z][a-z0-9_]*) TO \$\{RUNTIME_ROLE\}$`)

// checkGrant accepts only GRANT <privileges> ON <object> TO ${RUNTIME_ROLE},
// the privileges among SELECT, INSERT, UPDATE and DELETE, each at most once.
func checkGrant(sql string) error {
	m := grantForm.FindStringSubmatch(sql)
	if m == nil {
		return errors.New("a grant is GRANT <SELECT, INSERT, UPDATE, DELETE> ON <object> TO " + RoleToken)
	}
	seen := map[string]bool{}
	for _, p := range strings.Split(m[1], ", ") {
		if seen[p] {
			return fmt.Errorf("a grant names %s twice", p)
		}
		seen[p] = true
	}
	_, err := parseTable(m[2])
	return err
}

// printable reports whether data holds only printable ASCII, tab and
// newline, and otherwise the line of the first other byte.
func printable(data []byte) (int, bool) {
	line := 1
	for _, b := range data {
		switch {
		case b == '\n':
			line++
		case b == '\t', b >= 0x20 && b <= 0x7e:
		default:
			return line, false
		}
	}
	return line, true
}

// rolePattern is the role Substitute accepts: a lower-case unquoted
// identifier of at most 30 characters (the run roles amtest_<run>_g and a
// product role alike), never a reserved word and never PUBLIC.
var rolePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,29}$`)

// Substitute puts role in place of ${RUNTIME_ROLE}. A role outside
// rolePattern, a reserved word or PUBLIC in any case is refused.
func Substitute(sql, role string) (string, error) {
	if strings.EqualFold(role, "public") {
		return "", errors.New("schema: the runtime role is never PUBLIC")
	}
	if !rolePattern.MatchString(role) || reserved[role] {
		return "", fmt.Errorf("schema: %q is not a runtime role name (%s, not a reserved word)", role, rolePattern)
	}
	return strings.ReplaceAll(sql, RoleToken, role), nil
}

// applierTables are the schema applier's own tables (package applier): no
// statement of a schema file names one as its table, its referenced table or
// a grant's object.
var applierTables = []string{"schema_version", "schema_lease", "schema_progress"}

// parseTable is parseIdent for a table name, which is never one of the
// applier's own tables.
func parseTable(s string) (string, error) {
	if _, err := parseIdent(s); err != nil {
		return "", err
	}
	if slices.Contains(applierTables, s) {
		return "", fmt.Errorf("%q is a table of the schema applier", s)
	}
	return s, nil
}

func parseDotted(s string) (string, string, error) {
	m := dotted.FindStringSubmatch(s)
	if m == nil {
		return "", "", fmt.Errorf("%q is not <table>.<name> of object names", s)
	}
	if _, err := parseTable(m[1]); err != nil {
		return "", "", err
	}
	if _, err := parseIdent(m[2]); err != nil {
		return "", "", err
	}
	return m[1], m[2], nil
}

func parseTableCols(s string) (string, []string, error) {
	m := tableCols.FindStringSubmatch(s)
	if m == nil {
		return "", nil, fmt.Errorf("%q is not <table>(<column>,...)", s)
	}
	if _, err := parseTable(m[1]); err != nil {
		return "", nil, err
	}
	cols, err := parseList(m[2])
	return m[1], cols, err
}

func parseList(s string) ([]string, error) {
	parts := strings.Split(s, ",")
	seen := map[string]bool{}
	for _, p := range parts {
		if _, err := parseIdent(p); err != nil {
			return nil, err
		}
		if seen[p] {
			return nil, fmt.Errorf("column %q is named twice", p)
		}
		seen[p] = true
	}
	return parts, nil
}

func parseType(s string) (string, error) {
	switch s {
	case "id", "integer", "boolean", "time", "text":
		return s, nil
	}
	if m := stringT.FindStringSubmatch(s); m != nil {
		if n, _ := strconv.Atoi(m[1]); n <= 4000 {
			return s, nil
		}
	}
	return "", fmt.Errorf("%q is not a logical type (id, integer, boolean, string(1..4000), time, text)", s)
}
