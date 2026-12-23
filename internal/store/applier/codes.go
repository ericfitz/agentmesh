package applier

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sijms/go-ora/v2/network"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// The codes a resumed statement may answer when its object is already there
// (creations and changes) or already gone (drops), by engine. The lists come
// from the design, plus two additions of the plan: 42704, which Postgres
// answers for a constraint that is already gone, and 42P16, which it answers
// for a primary key added again (Catalog.Has checks the key's name, kind and
// columns as for any other). ORA-01418 (no such index) is Oracle's answer to a
// drop-index that is already done. IF NOT EXISTS is never used.
var (
	createCodes = map[dialect.Engine][]string{
		dialect.Oracle: {"ORA-00955", "ORA-01430", "ORA-01408", "ORA-02260", "ORA-02261", "ORA-02264",
			"ORA-02275", "ORA-01442", "ORA-01451"},
		dialect.Postgres: {"42P07", "42701", "42710", "42P16"},
	}
	dropCodes = map[dialect.Engine][]string{
		dialect.Oracle:   {"ORA-00942", "ORA-00904", "ORA-02443", "ORA-01418"},
		dialect.Postgres: {"42P01", "42703", "42704"},
	}
)

// tolerated is the list of codes a resumed statement of kind k may answer on
// engine e. seed, grant, an unknown kind and an unknown engine tolerate none.
func tolerated(e dialect.Engine, k dialect.Kind) []string {
	switch k {
	case dialect.KindTable, dialect.KindColumn, dialect.KindNotNull, dialect.KindNull,
		dialect.KindIndex, dialect.KindConstraint:
		return createCodes[e]
	case dialect.KindDropTable, dialect.KindDropColumn, dialect.KindDropConstraint, dialect.KindDropIndex:
		return dropCodes[e]
	}
	return nil
}

// codeOf is err's server code: "ORA-nnnnn" or a SQLSTATE; "" for any other
// error.
func codeOf(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	var oe *network.OracleError
	if errors.As(err, &oe) {
		return fmt.Sprintf("ORA-%05d", oe.ErrCode)
	}
	return ""
}

// isTolerated reports whether err carries one of the codes kind k tolerates
// on engine e.
func isTolerated(e dialect.Engine, k dialect.Kind, err error) bool {
	c := codeOf(err)
	return c != "" && slices.Contains(tolerated(e, k), c)
}

// oracleBuiltinRoles are Oracle-maintained roles a runtime role must never
// be, for a session that cannot read DBA_ROLES.ORACLE_MAINTAINED. Names are
// lower case: a runtime role matches the owner pattern and is written
// unquoted.
var oracleBuiltinRoles = []string{
	"connect", "resource", "dba", "select_catalog_role", "execute_catalog_role",
	"delete_catalog_role", "exp_full_database", "imp_full_database",
	"datapump_exp_full_database", "datapump_imp_full_database", "audit_admin",
	"audit_viewer", "capture_admin", "pdb_dba", "scheduler_admin",
	"gather_system_statistics", "recovery_catalog_owner", "recovery_catalog_user",
	"logstdby_administrator", "em_express_basic", "em_express_all", "dwrole",
	"soda_app", "graph_developer", "oml_developer", "console_developer",
	"application_trace_viewer", "dv_owner", "dv_admin", "dv_secanalyst",
	"lbac_dba", "olap_dba", "xdbadmin", "xs_resource", "aq_administrator_role",
	"aq_user_role", "cdb_dba", "sysumf_role", "optimizer_processing_rate",
	"db_developer_role", "pplb_role",
}

// builtinRole reports whether role is one of the engine's built-in roles,
// by name alone: on Postgres every pg_ role (the prefix is reserved), on
// Oracle the fixed list.
func builtinRole(e dialect.Engine, role string) bool {
	switch e {
	case dialect.Postgres:
		return strings.HasPrefix(role, "pg_")
	case dialect.Oracle:
		return slices.Contains(oracleBuiltinRoles, role)
	}
	return false
}
