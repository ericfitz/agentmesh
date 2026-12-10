-- +stmt table t(a)
CREATE TABLE t (a bigint)
-- +stmt column t.b string(0)
ALTER TABLE t ADD b text
