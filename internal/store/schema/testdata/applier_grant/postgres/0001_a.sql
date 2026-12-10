-- +stmt table t(a)
CREATE TABLE t (a bigint)
-- +stmt grant
GRANT SELECT ON schema_version TO ${RUNTIME_ROLE}
