-- +stmt table c_t(id,n)
CREATE TABLE c_t (
    id NUMBER(16) NOT NULL,
    n NUMBER(16),
    CONSTRAINT c_t_pk PRIMARY KEY (id)
)

-- +stmt constraint c_t.c_t_n_ck check(n)
ALTER TABLE c_t ADD CONSTRAINT c_t_n_ck CHECK (n > 0)
