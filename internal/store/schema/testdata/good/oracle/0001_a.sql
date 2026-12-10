-- +stmt table t(a)
CREATE TABLE t (a NUMBER(16))

-- +stmt constraint t.t_fk foreign-key(a) u(b)
ALTER TABLE t ADD CONSTRAINT t_fk FOREIGN KEY (a) REFERENCES u (b)
-- +stmt grant
GRANT SELECT ON t TO ${RUNTIME_ROLE}
