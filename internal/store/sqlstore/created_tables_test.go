package sqlstore

import (
	"reflect"
	"testing"
)

func TestCreatedTables(t *testing.T) {
	src := "-- CREATE TABLE commented (x INT);\nCREATE TABLE a (x INT);\n  create table if not exists b (\n x INT);\nCREATE VIRTUAL TABLE c USING fts5(x);\nINSERT INTO a VALUES (1);\nCREATE INDEX i ON a (x);\n"
	want := []string{"a", "b", "c"}
	if got := CreatedTables(src); !reflect.DeepEqual(got, want) {
		t.Fatalf("CreatedTables = %v, want %v", got, want)
	}
}

func TestCreatedTablesQuotedAndQualified(t *testing.T) {
	src := "CREATE TABLE \"q\" (x INT);\nCREATE TABLE main.r (x INT);\nCREATE TABLE IF NOT EXISTS public.\"s\" (x INT);\nCREATE TABLE `t` (x INT);\nCREATE TABLE [u] (x INT);\n"
	want := []string{"q", "r", "s", "t", "u"}
	if got := CreatedTables(src); !reflect.DeepEqual(got, want) {
		t.Fatalf("CreatedTables = %v, want %v", got, want)
	}
}

func TestCreatedColumns(t *testing.T) {
	src := `-- CREATE TABLE commented (zz INT);
CREATE TABLE a (
  id INTEGER PRIMARY KEY,
  "name" TEXT NOT NULL DEFAULT 'x,(y',  -- a comment, with (parens
  price NUMERIC(10, 2) NOT NULL,
  size_bytes INTEGER GENERATED ALWAYS AS (length(name) + 1) STORED,
  CONSTRAINT c CHECK (price > 0),
  PRIMARY KEY (id, name),
  UNIQUE (name),
  FOREIGN KEY (id) REFERENCES b(id),
  CHECK (id > 0)
);
CREATE VIRTUAL TABLE v USING fts5(subject, content);
CREATE TABLE b (id INT);
`
	want := map[string][]string{"a": {"id", "name", "price", "size_bytes"}, "b": {"id"}}
	if got := CreatedColumns(src); !reflect.DeepEqual(got, want) {
		t.Fatalf("CreatedColumns = %v, want %v", got, want)
	}
}
