-- +stmt table f_a(id,name)
CREATE TABLE f_a (
    id bigint NOT NULL,
    name text COLLATE "C" NOT NULL CONSTRAINT f_a_name_len CHECK (octet_length(name) <= 30),
    CONSTRAINT f_a_pk PRIMARY KEY (id)
)

-- +stmt table f_b(id)
CREATE TABLE f_b (
    id bigint NOT NULL,
    CONSTRAINT f_b_pk PRIMARY KEY (id)
)

-- +stmt index f_a_name_ix f_a(name)
CREATE INDEX f_a_name_ix ON f_a (name)

-- +stmt column f_b.extra integer
ALTER TABLE f_b ADD COLUMN extra bigint

-- +stmt grant
GRANT SELECT ON f_a TO ${RUNTIME_ROLE}
