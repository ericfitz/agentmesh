-- +stmt table t(a)
CREATE TABLE t (a bigint)
-- +stmt grant
GRANT SELECT ON t, u TO ${RUNTIME_ROLE}
