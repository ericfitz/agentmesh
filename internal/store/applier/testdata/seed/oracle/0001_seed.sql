-- +stmt table s_t(id,a)
CREATE TABLE s_t (
    id NUMBER(16) NOT NULL,
    a NUMBER(16),
    CONSTRAINT s_t_pk PRIMARY KEY (id)
)
-- +stmt seed
INSERT INTO s_t (id, a) VALUES (1, 1)
