-- +stmt table c_t(id,n)
CREATE TABLE c_t (
    id bigint NOT NULL,
    n bigint,
    CONSTRAINT c_t_pk PRIMARY KEY (id)
)

-- +stmt constraint c_t.c_t_n_ck check(n)
ALTER TABLE c_t ADD CONSTRAINT c_t_n_ck CHECK (n > 0)
