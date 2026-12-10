-- +stmt table t(a)
CREATE TABLE t (a NUMBER(16))
-- +stmt grant
GRANT SELECT ON t TO ${RUNTIME_ROLE}
