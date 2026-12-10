-- +stmt table t(a)
CREATE TABLE t (a bigint)
-- +stmt constraint t.t_pk primary(a)
ALTER TABLE t ADD CONSTRAINT t_pk PRIMARY KEY (a)
