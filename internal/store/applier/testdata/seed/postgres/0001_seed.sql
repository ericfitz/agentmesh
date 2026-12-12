-- +stmt table s_t(id,a)
CREATE TABLE s_t (
    id bigint NOT NULL,
    a bigint,
    CONSTRAINT s_t_pk PRIMARY KEY (id)
)
-- +stmt seed
INSERT INTO s_t (id, a) VALUES (1, 1)
