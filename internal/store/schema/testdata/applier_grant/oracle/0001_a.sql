-- +stmt table t(a)
CREATE TABLE t (a NUMBER(16))
-- +stmt grant
GRANT SELECT ON schema_version TO ${RUNTIME_ROLE}
