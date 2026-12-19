-- +stmt table k_parent(id)
CREATE TABLE k_parent (
    id bigint NOT NULL,
    CONSTRAINT k_parent_pk PRIMARY KEY (id)
)

-- +stmt table k_t(id,a,b)
CREATE TABLE k_t (
    id bigint NOT NULL,
    a bigint,
    b bigint
)

-- +stmt table k_gone(id)
CREATE TABLE k_gone (
    id bigint NOT NULL,
    CONSTRAINT k_gone_pk PRIMARY KEY (id)
)

-- +stmt column k_t.c integer
ALTER TABLE k_t ADD COLUMN c bigint

-- +stmt not-null k_t.c
ALTER TABLE k_t ALTER COLUMN c SET NOT NULL

-- +stmt null k_t.c
ALTER TABLE k_t ALTER COLUMN c DROP NOT NULL

-- +stmt index k_t_a_ix k_t(a)
CREATE INDEX k_t_a_ix ON k_t (a)

-- +stmt constraint k_t.k_t_pk primary-key(id)
ALTER TABLE k_t ADD CONSTRAINT k_t_pk PRIMARY KEY (id)

-- +stmt constraint k_t.k_t_b_uq unique(b)
ALTER TABLE k_t ADD CONSTRAINT k_t_b_uq UNIQUE (b)

-- +stmt constraint k_t.k_t_parent_fk foreign-key(a) k_parent(id)
ALTER TABLE k_t ADD CONSTRAINT k_t_parent_fk FOREIGN KEY (a) REFERENCES k_parent (id)

-- +stmt grant
GRANT SELECT ON k_t TO ${RUNTIME_ROLE}

-- +stmt drop-constraint k_t.k_t_b_uq
ALTER TABLE k_t DROP CONSTRAINT k_t_b_uq

-- +stmt drop-column k_t.c
ALTER TABLE k_t DROP COLUMN c

-- +stmt drop-table k_gone
DROP TABLE k_gone

-- +stmt drop-index k_t.k_t_a_ix
DROP INDEX k_t_a_ix
