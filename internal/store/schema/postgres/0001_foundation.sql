-- +stmt table lock_rows(name)
CREATE TABLE lock_rows (
    name text COLLATE "C" NOT NULL CONSTRAINT lock_rows_name_len CHECK (octet_length(name) <= 63),
    CONSTRAINT lock_rows_pk PRIMARY KEY (name)
)

-- +stmt table counters(name,value)
CREATE TABLE counters (
    name text COLLATE "C" NOT NULL CONSTRAINT counters_name_len CHECK (octet_length(name) <= 30),
    value bigint NOT NULL,
    CONSTRAINT counters_pk PRIMARY KEY (name)
) WITH (fillfactor = 50)

-- +stmt seed
INSERT INTO counters (name, value) VALUES ('commit_order', 0), ('watch', 0)

-- +stmt table identities(id,name,kind,admin,scope_id,created_at,retired_at)
CREATE TABLE identities (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    name text COLLATE "C" NOT NULL CONSTRAINT identities_name_len CHECK (octet_length(name) <= 63),
    kind text COLLATE "C" NOT NULL CONSTRAINT identities_kind_len CHECK (octet_length(kind) <= 8)
        CONSTRAINT identities_kind_ck CHECK (kind IN ('agent', 'human', 'server')),
    admin boolean NOT NULL,
    scope_id bigint,
    created_at timestamptz(3) NOT NULL,
    retired_at timestamptz(3),
    CONSTRAINT identities_pk PRIMARY KEY (id),
    CONSTRAINT identities_name_uq UNIQUE (name)
)

-- +stmt table server_tokens(id,token_hash,identity_id,expires_at,created_at)
CREATE TABLE server_tokens (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    token_hash text COLLATE "C" NOT NULL CONSTRAINT server_tokens_hash_len CHECK (octet_length(token_hash) <= 64),
    identity_id bigint NOT NULL CONSTRAINT server_tokens_identity_fk REFERENCES identities (id),
    expires_at timestamptz(3) NOT NULL,
    created_at timestamptz(3) NOT NULL,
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
