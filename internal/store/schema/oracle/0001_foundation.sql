-- +stmt table lock_rows(name)
CREATE TABLE lock_rows (
    name VARCHAR2(63 BYTE) NOT NULL,
    CONSTRAINT lock_rows_pk PRIMARY KEY (name)
)

-- +stmt table counters(name,value)
CREATE TABLE counters (
    name VARCHAR2(30 BYTE) NOT NULL,
    value NUMBER(16) NOT NULL,
    CONSTRAINT counters_pk PRIMARY KEY (name)
)

-- +stmt seed
INSERT INTO counters (name, value)
    SELECT 'commit_order', 0 FROM dual UNION ALL SELECT 'watch', 0 FROM dual

-- +stmt table identities(id,name,kind,admin,scope_id,created_at,retired_at)
CREATE TABLE identities (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    name VARCHAR2(63 BYTE) NOT NULL,
    kind VARCHAR2(8 BYTE) NOT NULL CONSTRAINT identities_kind_ck CHECK (kind IN ('agent', 'human', 'server')),
    admin NUMBER(1) NOT NULL CONSTRAINT identities_admin_ck CHECK (admin IN (0, 1)),
    scope_id NUMBER(16),
    created_at TIMESTAMP(3) NOT NULL,
    retired_at TIMESTAMP(3),
    CONSTRAINT identities_pk PRIMARY KEY (id),
    CONSTRAINT identities_name_uq UNIQUE (name)
)

-- +stmt table server_tokens(id,token_hash,identity_id,expires_at,created_at)
CREATE TABLE server_tokens (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    token_hash VARCHAR2(64 BYTE) NOT NULL,
    identity_id NUMBER(16) NOT NULL CONSTRAINT server_tokens_identity_fk REFERENCES identities (id),
    expires_at TIMESTAMP(3) NOT NULL,
    created_at TIMESTAMP(3) NOT NULL,
    CONSTRAINT server_tokens_pk PRIMARY KEY (id)
)

-- +stmt index server_tokens_hash_uq server_tokens(token_hash) unique
CREATE UNIQUE INDEX server_tokens_hash_uq ON server_tokens (token_hash)

-- +stmt index server_tokens_identity_ix server_tokens(identity_id)
CREATE INDEX server_tokens_identity_ix ON server_tokens (identity_id)

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON lock_rows TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON counters TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON identities TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON server_tokens TO ${RUNTIME_ROLE}
