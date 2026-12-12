package storetest

import (
	"strings"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// fixture is the statement list, run as the owner after the applier (which
// granted the runtime role USAGE on the schema on Postgres), that creates the
// probe tables in the plan's type mapping and grants them to the runtime role.
func fixture(e dialect.Engine, role string) []string {
	switch e {
	case dialect.Postgres:
		return []string{
			`CREATE TABLE probe_parent (
				id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991) CONSTRAINT probe_parent_pk PRIMARY KEY,
				name text COLLATE "C" NOT NULL CONSTRAINT probe_parent_name_len CHECK (octet_length(name) <= 100))`,
			`CREATE TABLE probe (
				id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991) CONSTRAINT probe_pk PRIMARY KEY,
				name text COLLATE "C" NOT NULL CONSTRAINT probe_name_len CHECK (octet_length(name) <= 100),
				n bigint,
				flag boolean,
				at timestamptz(3),
				parent_id bigint CONSTRAINT probe_parent_fk REFERENCES probe_parent (id),
				CONSTRAINT probe_name_uq UNIQUE (name))`,
			`CREATE INDEX probe_parent_id_ix ON probe (parent_id)`,
			`GRANT SELECT, INSERT, UPDATE, DELETE ON probe_parent, probe TO "` + role + `"`,
		}
	case dialect.Oracle:
		r := `"` + strings.ToUpper(role) + `"`
		return []string{
			`CREATE TABLE probe_parent (
				id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991) CONSTRAINT probe_parent_pk PRIMARY KEY,
				name VARCHAR2(100 BYTE) NOT NULL)`,
			`CREATE TABLE probe (
				id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991) CONSTRAINT probe_pk PRIMARY KEY,
				name VARCHAR2(100 BYTE) NOT NULL,
				n NUMBER(16),
				flag NUMBER(1) CONSTRAINT probe_flag_ck CHECK (flag IN (0, 1)),
				at TIMESTAMP(3),
				parent_id NUMBER(16) CONSTRAINT probe_parent_fk REFERENCES probe_parent (id),
				CONSTRAINT probe_name_uq UNIQUE (name))`,
			`CREATE INDEX probe_parent_id_ix ON probe (parent_id)`,
			`GRANT SELECT, INSERT, UPDATE, DELETE ON probe_parent TO ` + r,
			`GRANT SELECT, INSERT, UPDATE, DELETE ON probe TO ` + r,
		}
	}
	return nil
}
