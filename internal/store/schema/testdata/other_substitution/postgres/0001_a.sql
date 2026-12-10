-- +stmt table t(a)
CREATE TABLE t (a bigint)
-- +stmt grant
GRANT SELECT ON t TO ${OWNER}
