-- +stmt table t(a)
CREATE TABLE t (a bigint)
-- +stmt column t.session integer
ALTER TABLE t ADD session bigint
