-- +stmt table t(a)
CREATE TABLE t (a bigint)
-- +stmt grant
GRANT ALL ON t TO ${RUNTIME_ROLE}
