-- +stmt table t(a)
CREATE TABLE t (a bigint)
-- +stmt index T_ix t(a)
CREATE INDEX t_ix ON t (a)
