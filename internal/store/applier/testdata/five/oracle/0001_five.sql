-- +stmt table f_a(id,name)
CREATE TABLE f_a (
    id NUMBER(16) NOT NULL,
    name VARCHAR2(30 BYTE) NOT NULL,
    CONSTRAINT f_a_pk PRIMARY KEY (id)
)

-- +stmt table f_b(id)
CREATE TABLE f_b (
    id NUMBER(16) NOT NULL,
    CONSTRAINT f_b_pk PRIMARY KEY (id)
)

-- +stmt index f_a_name_ix f_a(name)
CREATE INDEX f_a_name_ix ON f_a (name)

-- +stmt column f_b.extra integer
ALTER TABLE f_b ADD extra NUMBER(16)

-- +stmt grant
GRANT SELECT ON f_a TO ${RUNTIME_ROLE}
