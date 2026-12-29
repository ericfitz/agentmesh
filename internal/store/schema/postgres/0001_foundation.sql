-- +stmt table lock_rows(name)
CREATE TABLE lock_rows (
    name text COLLATE "C" NOT NULL CONSTRAINT lock_rows_name_len CHECK (octet_length(name) <= 63),
    CONSTRAINT lock_rows_pk PRIMARY KEY (name)
)

-- +stmt seed
INSERT INTO lock_rows (name) VALUES ('bootstrap'), ('admins')

-- +stmt table counters(name,value,last_created_at)
CREATE TABLE counters (
    name text COLLATE "C" NOT NULL CONSTRAINT counters_name_len CHECK (octet_length(name) <= 30),
    value bigint NOT NULL,
    last_created_at timestamptz(3) NOT NULL,
    CONSTRAINT counters_pk PRIMARY KEY (name)
) WITH (fillfactor = 50)

-- +stmt seed
INSERT INTO counters (name, value, last_created_at)
    VALUES ('commit_order', 0, (SELECT clock_timestamp())), ('watch', 0, (SELECT clock_timestamp())), ('task_graph', 0, (SELECT clock_timestamp()))

-- +stmt table scopes(id,name,state,created_at,done_at,retired_at)
CREATE TABLE scopes (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    name text COLLATE "C" NOT NULL CONSTRAINT sco_name_len CHECK (octet_length(name) <= 63),
    state text COLLATE "C" NOT NULL CONSTRAINT sco_state_len CHECK (octet_length(state) <= 8)
        CONSTRAINT sco_state_ck CHECK (state IN ('open', 'done', 'retired')),
    created_at timestamptz(3) NOT NULL,
    done_at timestamptz(3),
    retired_at timestamptz(3),
    CONSTRAINT sco_pk PRIMARY KEY (id),
    CONSTRAINT sco_name_uq UNIQUE (name)
)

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
    CONSTRAINT identities_name_uq UNIQUE (name),
    CONSTRAINT identities_scope_fk FOREIGN KEY (scope_id) REFERENCES scopes (id),
    CONSTRAINT identities_admin_scope_ck CHECK (admin = false OR scope_id IS NULL)
)

-- +stmt index identities_scope_ix identities(scope_id)
CREATE INDEX identities_scope_ix ON identities (scope_id)

-- +stmt seed
INSERT INTO identities (name, kind, admin, created_at) VALUES ('server', 'server', false, (SELECT clock_timestamp()))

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

-- +stmt table credentials(id,identity_id,kind,secret_hash,created_at,revoked_at,live_identity_id)
CREATE TABLE credentials (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    identity_id bigint NOT NULL CONSTRAINT cred_identity_id_fk REFERENCES identities (id),
    kind text COLLATE "C" NOT NULL CONSTRAINT cred_kind_len CHECK (octet_length(kind) <= 20)
        CONSTRAINT cred_kind_ck CHECK (kind IN ('client_secret_basic', 'private_key_jwt')),
    secret_hash text COLLATE "C" CONSTRAINT cred_secret_hash_len CHECK (octet_length(secret_hash) <= 64),
    created_at timestamptz(3) NOT NULL,
    revoked_at timestamptz(3),
    live_identity_id bigint,
    CONSTRAINT cred_pk PRIMARY KEY (id),
    CONSTRAINT cred_live_identity_id_uq UNIQUE (live_identity_id),
    CONSTRAINT cred_hash_ck CHECK ((kind = 'client_secret_basic' AND secret_hash IS NOT NULL) OR (kind <> 'client_secret_basic' AND secret_hash IS NULL)),
    CONSTRAINT cred_live_ck CHECK ((live_identity_id IS NULL AND revoked_at IS NOT NULL) OR (live_identity_id IS NOT NULL AND live_identity_id = identity_id AND revoked_at IS NULL))
)

-- +stmt index cred_identity_id_ix credentials(identity_id)
CREATE INDEX cred_identity_id_ix ON credentials (identity_id)

-- +stmt table credential_keys(id,credential_id,ordinal,kty,crv,alg,kid,x,y)
CREATE TABLE credential_keys (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    credential_id bigint NOT NULL CONSTRAINT ckey_credential_id_fk REFERENCES credentials (id),
    ordinal bigint NOT NULL CONSTRAINT ckey_ordinal_ck CHECK (ordinal BETWEEN 1 AND 10),
    kty text COLLATE "C" NOT NULL CONSTRAINT ckey_kty_len CHECK (octet_length(kty) <= 8),
    crv text COLLATE "C" NOT NULL CONSTRAINT ckey_crv_len CHECK (octet_length(crv) <= 16),
    alg text COLLATE "C" NOT NULL CONSTRAINT ckey_alg_len CHECK (octet_length(alg) <= 8),
    kid text COLLATE "C" CONSTRAINT ckey_kid_len CHECK (octet_length(kid) <= 128),
    x text COLLATE "C" NOT NULL CONSTRAINT ckey_x_len CHECK (octet_length(x) <= 128),
    y text COLLATE "C" CONSTRAINT ckey_y_len CHECK (octet_length(y) <= 128),
    CONSTRAINT ckey_pk PRIMARY KEY (id),
    CONSTRAINT ckey_credential_id_ordinal_uq UNIQUE (credential_id, ordinal)
)

-- +stmt table reg_tokens(id,identity_id,token_hash,created_at,revoked_at,live_identity_id,grace_until)
CREATE TABLE reg_tokens (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    identity_id bigint NOT NULL CONSTRAINT regt_identity_id_fk REFERENCES identities (id),
    token_hash text COLLATE "C" NOT NULL CONSTRAINT regt_token_hash_len CHECK (octet_length(token_hash) <= 64),
    created_at timestamptz(3) NOT NULL,
    revoked_at timestamptz(3),
    live_identity_id bigint,
    grace_until timestamptz(3),
    CONSTRAINT regt_pk PRIMARY KEY (id),
    CONSTRAINT regt_token_hash_uq UNIQUE (token_hash),
    CONSTRAINT regt_live_identity_id_uq UNIQUE (live_identity_id),
    CONSTRAINT regt_live_ck CHECK ((live_identity_id IS NULL AND revoked_at IS NOT NULL) OR (live_identity_id IS NOT NULL AND live_identity_id = identity_id AND revoked_at IS NULL))
)

-- +stmt index regt_grace_ix reg_tokens(identity_id,grace_until)
CREATE INDEX regt_grace_ix ON reg_tokens (identity_id, grace_until)

-- +stmt table enroll_tokens(id,token_hash,label,identity_name,identity_id,scope_id,uses_left,expires_at,created_at,replaces,revoked_at)
CREATE TABLE enroll_tokens (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    token_hash text COLLATE "C" NOT NULL CONSTRAINT enrt_token_hash_len CHECK (octet_length(token_hash) <= 64),
    label text COLLATE "C" CONSTRAINT enrt_label_len CHECK (octet_length(label) <= 63),
    identity_name text COLLATE "C" CONSTRAINT enrt_identity_name_len CHECK (octet_length(identity_name) <= 63),
    identity_id bigint CONSTRAINT enrt_identity_id_fk REFERENCES identities (id),
    scope_id bigint CONSTRAINT enrt_scope_id_fk REFERENCES scopes (id),
    uses_left bigint NOT NULL CONSTRAINT enrt_uses_left_ck CHECK (uses_left BETWEEN 0 AND 1000),
    expires_at timestamptz(3) NOT NULL,
    created_at timestamptz(3) NOT NULL,
    replaces boolean NOT NULL,
    revoked_at timestamptz(3),
    CONSTRAINT enrt_pk PRIMARY KEY (id),
    CONSTRAINT enrt_token_hash_uq UNIQUE (token_hash)
)

-- +stmt index enrt_identity_name_ix enroll_tokens(identity_name)
CREATE INDEX enrt_identity_name_ix ON enroll_tokens (identity_name)

-- +stmt index enrt_identity_id_ix enroll_tokens(identity_id)
CREATE INDEX enrt_identity_id_ix ON enroll_tokens (identity_id)

-- +stmt index enrt_scope_id_ix enroll_tokens(scope_id)
CREATE INDEX enrt_scope_id_ix ON enroll_tokens (scope_id)

-- +stmt table assertion_jtis(identity_id,jti,expires_at)
CREATE TABLE assertion_jtis (
    identity_id bigint NOT NULL CONSTRAINT ajti_identity_id_fk REFERENCES identities (id),
    jti text COLLATE "C" NOT NULL CONSTRAINT ajti_jti_len CHECK (octet_length(jti) <= 256),
    expires_at timestamptz(3) NOT NULL,
    CONSTRAINT ajti_pk PRIMARY KEY (identity_id, jti)
)

-- +stmt index ajti_expires_at_ix assertion_jtis(expires_at)
CREATE INDEX ajti_expires_at_ix ON assertion_jtis (expires_at)

-- +stmt table admin_refs(id,identity_id,created_at)
CREATE TABLE admin_refs (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    identity_id bigint NOT NULL CONSTRAINT admr_identity_id_fk REFERENCES identities (id),
    created_at timestamptz(3) NOT NULL,
    CONSTRAINT admr_pk PRIMARY KEY (id),
    CONSTRAINT admr_identity_id_uq UNIQUE (identity_id)
)

-- +stmt table bootstrap_bindings(id,entry_kind,entry_name,object_id,created_at)
CREATE TABLE bootstrap_bindings (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    entry_kind text COLLATE "C" NOT NULL CONSTRAINT bind_entry_kind_len CHECK (octet_length(entry_kind) <= 20)
        CONSTRAINT bind_entry_kind_ck CHECK (entry_kind IN ('identity', 'scope', 'channel', 'enroll_token')),
    entry_name text COLLATE "C" NOT NULL CONSTRAINT bind_entry_name_len CHECK (octet_length(entry_name) <= 256),
    object_id bigint NOT NULL,
    created_at timestamptz(3) NOT NULL,
    CONSTRAINT bind_pk PRIMARY KEY (id),
    CONSTRAINT bind_entry_kind_object_id_uq UNIQUE (entry_kind, object_id)
)

-- +stmt index bind_entry_kind_name_ix bootstrap_bindings(entry_kind,entry_name) unique
CREATE UNIQUE INDEX bind_entry_kind_name_ix ON bootstrap_bindings (entry_kind, entry_name)

-- +stmt table markers(name,created_at)
CREATE TABLE markers (
    name text COLLATE "C" NOT NULL CONSTRAINT mark_name_len CHECK (octet_length(name) <= 63),
    created_at timestamptz(3) NOT NULL,
    CONSTRAINT mark_pk PRIMARY KEY (name)
)

-- +stmt table shared_settings(name,value,updated_at)
CREATE TABLE shared_settings (
    name text COLLATE "C" NOT NULL CONSTRAINT sset_name_len CHECK (octet_length(name) <= 63),
    value text COLLATE "C" NOT NULL CONSTRAINT sset_value_len CHECK (octet_length(value) <= 256),
    updated_at timestamptz(3) NOT NULL,
    CONSTRAINT sset_pk PRIMARY KEY (name)
)

-- +stmt table channels(id,name,live_name,kind,scope_id,creator_id,owner_id,created_at,deleted_at,catchup_max_messages,chat_days,task_revision_days,memory_days,idle_days)
CREATE TABLE channels (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    name text COLLATE "C" NOT NULL CONSTRAINT chan_name_len CHECK (octet_length(name) <= 256),
    live_name text COLLATE "C" CONSTRAINT chan_live_name_len CHECK (octet_length(live_name) <= 256),
    kind text COLLATE "C" NOT NULL CONSTRAINT chan_kind_len CHECK (octet_length(kind) <= 8)
        CONSTRAINT chan_kind_ck CHECK (kind IN ('chat', 'tasks', 'memory', 'inbox')),
    scope_id bigint CONSTRAINT chan_scope_id_fk REFERENCES scopes (id),
    creator_id bigint CONSTRAINT chan_creator_id_fk REFERENCES identities (id),
    owner_id bigint CONSTRAINT chan_owner_id_fk REFERENCES identities (id),
    created_at timestamptz(3) NOT NULL,
    deleted_at timestamptz(3),
    catchup_max_messages bigint CONSTRAINT chan_catchup_max_messages_ck CHECK (catchup_max_messages BETWEEN 1 AND 10000),
    chat_days bigint CONSTRAINT chan_chat_days_ck CHECK (chat_days BETWEEN 1 AND 36500),
    task_revision_days bigint CONSTRAINT chan_task_revision_days_ck CHECK (task_revision_days BETWEEN 1 AND 36500),
    memory_days bigint CONSTRAINT chan_memory_days_ck CHECK (memory_days BETWEEN 1 AND 36500),
    idle_days bigint CONSTRAINT chan_idle_days_ck CHECK (idle_days BETWEEN 1 AND 36500),
    CONSTRAINT chan_pk PRIMARY KEY (id),
    CONSTRAINT chan_live_name_uq UNIQUE (live_name),
    CONSTRAINT chan_owner_id_uq UNIQUE (owner_id),
    CONSTRAINT chan_owner_ck CHECK ((kind = 'inbox' AND owner_id IS NOT NULL) OR (kind <> 'inbox' AND owner_id IS NULL)),
    CONSTRAINT chan_live_ck CHECK ((live_name IS NULL AND deleted_at IS NOT NULL) OR (live_name IS NOT NULL AND live_name = name AND deleted_at IS NULL))
)

-- +stmt index chan_scope_id_ix channels(scope_id)
CREATE INDEX chan_scope_id_ix ON channels (scope_id)

-- +stmt index chan_creator_id_ix channels(creator_id)
CREATE INDEX chan_creator_id_ix ON channels (creator_id)

-- +stmt table acl_identities(channel_id,identity_id,permissions)
CREATE TABLE acl_identities (
    channel_id bigint NOT NULL CONSTRAINT acli_channel_id_fk REFERENCES channels (id),
    identity_id bigint NOT NULL CONSTRAINT acli_identity_id_fk REFERENCES identities (id),
    permissions bigint NOT NULL CONSTRAINT acli_permissions_ck CHECK (permissions BETWEEN 1 AND 15),
    CONSTRAINT acli_pk PRIMARY KEY (channel_id, identity_id)
)

-- +stmt index acli_identity_id_ix acl_identities(identity_id)
CREATE INDEX acli_identity_id_ix ON acl_identities (identity_id)

-- +stmt table acl_groups(channel_id,group_name,permissions)
CREATE TABLE acl_groups (
    channel_id bigint NOT NULL CONSTRAINT aclg_channel_id_fk REFERENCES channels (id),
    group_name text COLLATE "C" NOT NULL CONSTRAINT aclg_group_name_len CHECK (octet_length(group_name) <= 16)
        CONSTRAINT aclg_group_name_ck CHECK (group_name IN ('everyone', 'admins', 'humans')),
    permissions bigint NOT NULL CONSTRAINT aclg_permissions_ck CHECK (permissions BETWEEN 1 AND 15),
    CONSTRAINT aclg_pk PRIMARY KEY (channel_id, group_name)
)

-- +stmt table search_items(id,words)
CREATE TABLE search_items (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    words tsvector NOT NULL,
    CONSTRAINT sitem_pk PRIMARY KEY (id)
)

-- +stmt index sitem_words_ix search_items(words) text
CREATE INDEX sitem_words_ix ON search_items USING gin (words)

-- +stmt table messages(seq,channel_id,sender_id,sender_kind,session_id,display_name,created_at,msg_type,subject,content,reply_to,thread_root,redacted,size_bytes,task_id,task_revision,memory_id,memory_revision,search_id,detail)
CREATE TABLE messages (
    seq bigint NOT NULL,
    channel_id bigint NOT NULL CONSTRAINT msg_channel_id_fk REFERENCES channels (id),
    sender_id bigint NOT NULL CONSTRAINT msg_sender_id_fk REFERENCES identities (id),
    sender_kind text COLLATE "C" NOT NULL CONSTRAINT msg_sender_kind_len CHECK (octet_length(sender_kind) <= 8)
        CONSTRAINT msg_sender_kind_ck CHECK (sender_kind IN ('agent', 'human', 'server')),
    session_id bigint,
    display_name text COLLATE "C" CONSTRAINT msg_display_name_len CHECK (octet_length(display_name) <= 200),
    created_at timestamptz(3) NOT NULL,
    msg_type text COLLATE "C" NOT NULL CONSTRAINT msg_msg_type_len CHECK (octet_length(msg_type) <= 12)
        CONSTRAINT msg_msg_type_ck CHECK (msg_type IN ('chat', 'task', 'memory', 'acl_change', 'notice')),
    subject text COLLATE "C" CONSTRAINT msg_subject_len CHECK (octet_length(subject) <= 200),
    content text COLLATE "C" CONSTRAINT msg_content_len CHECK (octet_length(content) <= 65536),
    reply_to bigint,
    thread_root bigint NOT NULL,
    redacted boolean NOT NULL,
    size_bytes bigint NOT NULL CONSTRAINT msg_size_bytes_ck CHECK (size_bytes >= 1),
    task_id bigint,
    task_revision bigint,
    memory_id bigint,
    memory_revision bigint,
    search_id bigint CONSTRAINT msg_search_fk REFERENCES search_items (id) DEFERRABLE INITIALLY DEFERRED,
    detail text COLLATE "C" CONSTRAINT msg_detail_len CHECK (octet_length(detail) <= 262144),
    CONSTRAINT msg_pk PRIMARY KEY (seq),
    CONSTRAINT msg_content_ck CHECK ((content IS NOT NULL AND msg_type = 'chat' AND redacted = false) OR (content IS NULL AND (msg_type <> 'chat' OR redacted = true))),
    CONSTRAINT msg_task_ck CHECK ((msg_type = 'task' AND task_id IS NOT NULL AND task_revision IS NOT NULL) OR (msg_type <> 'task' AND task_id IS NULL AND task_revision IS NULL)),
    CONSTRAINT msg_memory_ck CHECK ((msg_type = 'memory' AND memory_id IS NOT NULL AND memory_revision IS NOT NULL) OR (msg_type <> 'memory' AND memory_id IS NULL AND memory_revision IS NULL)),
    CONSTRAINT msg_detail_ck CHECK ((detail IS NOT NULL AND msg_type IN ('acl_change', 'notice')) OR (detail IS NULL AND msg_type NOT IN ('acl_change', 'notice'))),
    CONSTRAINT msg_search_uq UNIQUE (search_id),
    CONSTRAINT msg_redacted_subject_ck CHECK (redacted = false OR subject IS NULL),
    CONSTRAINT msg_search_ck CHECK (search_id IS NULL OR (msg_type = 'chat' AND redacted = false))
)

-- +stmt index msg_channel_seq_ix messages(channel_id,seq)
CREATE INDEX msg_channel_seq_ix ON messages (channel_id, seq)

-- +stmt index msg_channel_thread_seq_ix messages(channel_id,thread_root,seq)
CREATE INDEX msg_channel_thread_seq_ix ON messages (channel_id, thread_root, seq)

-- +stmt index msg_sender_id_ix messages(sender_id)
CREATE INDEX msg_sender_id_ix ON messages (sender_id)

-- +stmt index msg_task_rev_uq messages(task_id,task_revision) unique
CREATE UNIQUE INDEX msg_task_rev_uq ON messages (task_id, task_revision)

-- +stmt index msg_memory_rev_uq messages(memory_id,memory_revision) unique
CREATE UNIQUE INDEX msg_memory_rev_uq ON messages (memory_id, memory_revision)

-- +stmt table message_metadata(seq,meta_key,meta_value)
CREATE TABLE message_metadata (
    seq bigint NOT NULL CONSTRAINT mmeta_seq_fk REFERENCES messages (seq),
    meta_key text COLLATE "C" NOT NULL CONSTRAINT mmeta_meta_key_len CHECK (octet_length(meta_key) <= 64),
    meta_value text COLLATE "C" NOT NULL CONSTRAINT mmeta_meta_value_len CHECK (octet_length(meta_value) <= 1024),
    CONSTRAINT mmeta_pk PRIMARY KEY (seq, meta_key)
)

-- +stmt table tasks(id,channel_id,revision,is_comment,parent_id,rank_key,status,owner_id,priority,leased_until,deferred,deferred_until,search_id)
CREATE TABLE tasks (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    channel_id bigint NOT NULL CONSTRAINT task_channel_id_fk REFERENCES channels (id),
    revision bigint NOT NULL CONSTRAINT task_revision_ck CHECK (revision >= 1),
    is_comment boolean NOT NULL,
    parent_id bigint,
    rank_key text COLLATE "C" CONSTRAINT task_rank_key_len CHECK (octet_length(rank_key) <= 64),
    status text COLLATE "C" CONSTRAINT task_status_len CHECK (octet_length(status) <= 12)
        CONSTRAINT task_status_ck CHECK (status IN ('pending', 'in_progress', 'completed', 'rejected')),
    owner_id bigint CONSTRAINT task_owner_id_fk REFERENCES identities (id),
    priority bigint CONSTRAINT task_priority_ck CHECK (priority BETWEEN 0 AND 4),
    leased_until timestamptz(3),
    deferred boolean NOT NULL,
    deferred_until timestamptz(3),
    search_id bigint NOT NULL CONSTRAINT task_search_fk REFERENCES search_items (id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT task_pk PRIMARY KEY (id),
    CONSTRAINT task_parent_id_fk FOREIGN KEY (parent_id) REFERENCES tasks (id),
    CONSTRAINT task_comment_ck CHECK ((is_comment = false AND status IS NOT NULL AND rank_key IS NOT NULL) OR (is_comment = true AND parent_id IS NOT NULL AND status IS NULL AND rank_key IS NULL AND owner_id IS NULL AND priority IS NULL AND leased_until IS NULL)),
    CONSTRAINT task_owner_ck CHECK (status <> 'in_progress' OR owner_id IS NOT NULL),
    CONSTRAINT task_lease_ck CHECK (leased_until IS NULL OR status = 'in_progress'),
    CONSTRAINT task_deferral_ck CHECK ((deferred = false AND deferred_until IS NULL) OR (status IS NOT NULL AND status = 'pending' AND (deferred = false OR deferred_until IS NULL))),
    CONSTRAINT task_search_uq UNIQUE (search_id)
)

-- +stmt index task_channel_status_ix tasks(channel_id,status)
CREATE INDEX task_channel_status_ix ON tasks (channel_id, status)

-- +stmt index task_parent_id_ix tasks(parent_id)
CREATE INDEX task_parent_id_ix ON tasks (parent_id)

-- +stmt index task_owner_id_ix tasks(owner_id)
CREATE INDEX task_owner_id_ix ON tasks (owner_id)

-- +stmt table task_revisions(task_id,revision,subject,description,size_bytes,status,owner_id,priority,rank_key,parent_id,leased_until,reclaimed_from,reclaimed_at,deferred,deferred_until)
CREATE TABLE task_revisions (
    task_id bigint NOT NULL CONSTRAINT trev_task_id_fk REFERENCES tasks (id),
    revision bigint NOT NULL CONSTRAINT trev_revision_ck CHECK (revision >= 1),
    subject text COLLATE "C" NOT NULL CONSTRAINT trev_subject_len CHECK (octet_length(subject) <= 200),
    description text COLLATE "C" CONSTRAINT trev_description_len CHECK (octet_length(description) <= 65536),
    size_bytes bigint NOT NULL CONSTRAINT trev_size_bytes_ck CHECK (size_bytes >= 1),
    status text COLLATE "C" CONSTRAINT trev_status_len CHECK (octet_length(status) <= 12),
    owner_id bigint,
    priority bigint,
    rank_key text COLLATE "C" CONSTRAINT trev_rank_key_len CHECK (octet_length(rank_key) <= 64),
    parent_id bigint,
    leased_until timestamptz(3),
    reclaimed_from bigint,
    reclaimed_at timestamptz(3),
    deferred boolean NOT NULL,
    deferred_until timestamptz(3),
    CONSTRAINT trev_pk PRIMARY KEY (task_id, revision)
)

-- +stmt table task_revision_maps(task_id,revision,map_kind,map_key,map_value)
CREATE TABLE task_revision_maps (
    task_id bigint NOT NULL,
    revision bigint NOT NULL,
    map_kind text COLLATE "C" NOT NULL CONSTRAINT trmap_map_kind_len CHECK (octet_length(map_kind) <= 8)
        CONSTRAINT trmap_map_kind_ck CHECK (map_kind IN ('metadata', 'context')),
    map_key text COLLATE "C" NOT NULL CONSTRAINT trmap_map_key_len CHECK (octet_length(map_key) <= 64),
    map_value text COLLATE "C" NOT NULL CONSTRAINT trmap_map_value_len CHECK (octet_length(map_value) <= 1024),
    CONSTRAINT trmap_pk PRIMARY KEY (task_id, revision, map_kind, map_key),
    CONSTRAINT trmap_revision_fk FOREIGN KEY (task_id, revision) REFERENCES task_revisions (task_id, revision)
)

-- +stmt table task_revision_refs(task_id,revision,ordinal,ref_type,target_id)
CREATE TABLE task_revision_refs (
    task_id bigint NOT NULL,
    revision bigint NOT NULL,
    ordinal bigint NOT NULL CONSTRAINT trref_ordinal_ck CHECK (ordinal >= 1),
    ref_type text COLLATE "C" NOT NULL CONSTRAINT trref_ref_type_len CHECK (octet_length(ref_type) <= 12)
        CONSTRAINT trref_ref_type_ck CHECK (ref_type IN ('blocked_by', 'relates_to', 'duplicates', 'supersedes')),
    target_id bigint NOT NULL,
    CONSTRAINT trref_pk PRIMARY KEY (task_id, revision, ordinal),
    CONSTRAINT trref_revision_fk FOREIGN KEY (task_id, revision) REFERENCES task_revisions (task_id, revision)
)

-- +stmt index trref_target_id_ix task_revision_refs(target_id)
CREATE INDEX trref_target_id_ix ON task_revision_refs (target_id)

-- +stmt table memories(id,channel_id,revision,accessed_at,search_id,pruned,served_count,used_count,used_at,grace_start,grace_served,flagged_at,flagged_served)
CREATE TABLE memories (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    channel_id bigint NOT NULL CONSTRAINT mem_channel_id_fk REFERENCES channels (id),
    revision bigint NOT NULL CONSTRAINT mem_revision_ck CHECK (revision >= 1),
    accessed_at timestamptz(3) NOT NULL,
    search_id bigint NOT NULL CONSTRAINT mem_search_fk REFERENCES search_items (id) DEFERRABLE INITIALLY DEFERRED,
    pruned boolean NOT NULL,
    served_count bigint NOT NULL,
    used_count bigint NOT NULL,
    used_at timestamptz(3),
    grace_start timestamptz(3) NOT NULL,
    grace_served bigint NOT NULL,
    flagged_at timestamptz(3),
    flagged_served bigint,
    CONSTRAINT mem_pk PRIMARY KEY (id),
    CONSTRAINT mem_search_uq UNIQUE (search_id),
    CONSTRAINT mem_flag_ck CHECK ((flagged_at IS NULL AND flagged_served IS NULL) OR (flagged_at IS NOT NULL AND flagged_served IS NOT NULL))
)

-- +stmt index mem_channel_id_ix memories(channel_id)
CREATE INDEX mem_channel_id_ix ON memories (channel_id)

-- +stmt table memory_revisions(memory_id,revision,subject,content,size_bytes)
CREATE TABLE memory_revisions (
    memory_id bigint NOT NULL CONSTRAINT mrev_memory_id_fk REFERENCES memories (id),
    revision bigint NOT NULL CONSTRAINT mrev_revision_ck CHECK (revision >= 1),
    subject text COLLATE "C" CONSTRAINT mrev_subject_len CHECK (octet_length(subject) <= 200),
    content text COLLATE "C" NOT NULL CONSTRAINT mrev_content_len CHECK (octet_length(content) <= 65536),
    size_bytes bigint NOT NULL CONSTRAINT mrev_size_bytes_ck CHECK (size_bytes >= 1),
    CONSTRAINT mrev_pk PRIMARY KEY (memory_id, revision)
)

-- +stmt table memory_revision_maps(memory_id,revision,map_kind,map_key,map_value)
CREATE TABLE memory_revision_maps (
    memory_id bigint NOT NULL,
    revision bigint NOT NULL,
    map_kind text COLLATE "C" NOT NULL CONSTRAINT mrmap_map_kind_len CHECK (octet_length(map_kind) <= 8)
        CONSTRAINT mrmap_map_kind_ck CHECK (map_kind IN ('metadata', 'context')),
    map_key text COLLATE "C" NOT NULL CONSTRAINT mrmap_map_key_len CHECK (octet_length(map_key) <= 64),
    map_value text COLLATE "C" NOT NULL CONSTRAINT mrmap_map_value_len CHECK (octet_length(map_value) <= 1024),
    CONSTRAINT mrmap_pk PRIMARY KEY (memory_id, revision, map_kind, map_key),
    CONSTRAINT mrmap_revision_fk FOREIGN KEY (memory_id, revision) REFERENCES memory_revisions (memory_id, revision)
)

-- +stmt table memory_revision_tags(memory_id,revision,tag)
CREATE TABLE memory_revision_tags (
    memory_id bigint NOT NULL,
    revision bigint NOT NULL,
    tag text COLLATE "C" NOT NULL CONSTRAINT mrtag_tag_len CHECK (octet_length(tag) <= 32),
    CONSTRAINT mrtag_pk PRIMARY KEY (memory_id, revision, tag),
    CONSTRAINT mrtag_revision_fk FOREIGN KEY (memory_id, revision) REFERENCES memory_revisions (memory_id, revision)
)

-- +stmt table sessions(id,identity_id,display_name,hint,resume_hash,opened_at,lease_expires_at,closed_at,next_batch_no,last_acked_batch,pending_batch_no,watch_generation)
CREATE TABLE sessions (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    identity_id bigint NOT NULL CONSTRAINT sess_identity_id_fk REFERENCES identities (id),
    display_name text COLLATE "C" NOT NULL CONSTRAINT sess_display_name_len CHECK (octet_length(display_name) <= 200),
    hint text COLLATE "C" CONSTRAINT sess_hint_len CHECK (octet_length(hint) <= 63),
    resume_hash text COLLATE "C" NOT NULL CONSTRAINT sess_resume_hash_len CHECK (octet_length(resume_hash) <= 64),
    opened_at timestamptz(3) NOT NULL,
    lease_expires_at timestamptz(3) NOT NULL,
    closed_at timestamptz(3),
    next_batch_no bigint NOT NULL,
    last_acked_batch bigint NOT NULL,
    pending_batch_no bigint,
    watch_generation bigint NOT NULL,
    CONSTRAINT sess_pk PRIMARY KEY (id),
    CONSTRAINT sess_resume_hash_uq UNIQUE (resume_hash)
)

-- +stmt index sess_unclosed_ix sessions(identity_id,closed_at,id)
CREATE INDEX sess_unclosed_ix ON sessions (identity_id, closed_at, id)

-- +stmt table subscriptions(id,identity_id,channel_id,created_at,start_seq,acked_seq)
CREATE TABLE subscriptions (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    identity_id bigint NOT NULL CONSTRAINT subs_identity_id_fk REFERENCES identities (id),
    channel_id bigint NOT NULL CONSTRAINT subs_channel_id_fk REFERENCES channels (id),
    created_at timestamptz(3) NOT NULL,
    start_seq bigint NOT NULL,
    acked_seq bigint,
    CONSTRAINT subs_pk PRIMARY KEY (id),
    CONSTRAINT subs_identity_id_channel_id_uq UNIQUE (identity_id, channel_id)
)

-- +stmt index subs_channel_id_ix subscriptions(channel_id)
CREATE INDEX subs_channel_id_ix ON subscriptions (channel_id)

-- +stmt table cursors(session_id,subscription_id,seq,gap_from_seq)
CREATE TABLE cursors (
    session_id bigint NOT NULL CONSTRAINT curs_session_id_fk REFERENCES sessions (id),
    subscription_id bigint NOT NULL CONSTRAINT curs_subscription_id_fk REFERENCES subscriptions (id),
    seq bigint NOT NULL,
    gap_from_seq bigint,
    CONSTRAINT curs_pk PRIMARY KEY (session_id, subscription_id)
)

-- +stmt index curs_subscription_id_ix cursors(subscription_id)
CREATE INDEX curs_subscription_id_ix ON cursors (subscription_id)

-- +stmt table batch_items(session_id,seq,channel_id)
CREATE TABLE batch_items (
    session_id bigint NOT NULL CONSTRAINT bitm_session_id_fk REFERENCES sessions (id),
    seq bigint NOT NULL,
    channel_id bigint NOT NULL,
    CONSTRAINT bitm_pk PRIMARY KEY (session_id, seq)
)

-- +stmt table batch_channels(session_id,subscription_id,channel_id,end_seq,held_below_seq,gap_from_seq,gap_to_seq,gap_reason)
CREATE TABLE batch_channels (
    session_id bigint NOT NULL CONSTRAINT bchn_session_id_fk REFERENCES sessions (id),
    subscription_id bigint NOT NULL,
    channel_id bigint NOT NULL,
    end_seq bigint NOT NULL,
    held_below_seq bigint,
    gap_from_seq bigint,
    gap_to_seq bigint,
    gap_reason text COLLATE "C" CONSTRAINT bchn_gap_reason_len CHECK (octet_length(gap_reason) <= 12)
        CONSTRAINT bchn_gap_reason_ck CHECK (gap_reason IN ('retention', 'catch_up')),
    CONSTRAINT bchn_pk PRIMARY KEY (session_id, subscription_id)
)

-- +stmt table idem_receipts(id,identity_id,idem_key,operation,request_hash,attempt,started_at,completed_at,http_status,result_id,result_seq,result_ref,result_time,problem_code,errors)
CREATE TABLE idem_receipts (
    id bigint GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    identity_id bigint NOT NULL CONSTRAINT idem_identity_id_fk REFERENCES identities (id),
    idem_key text COLLATE "C" NOT NULL CONSTRAINT idem_idem_key_len CHECK (octet_length(idem_key) <= 128),
    operation text COLLATE "C" NOT NULL CONSTRAINT idem_operation_len CHECK (octet_length(operation) <= 40),
    request_hash text COLLATE "C" NOT NULL CONSTRAINT idem_request_hash_len CHECK (octet_length(request_hash) <= 64),
    attempt text COLLATE "C" NOT NULL CONSTRAINT idem_attempt_len CHECK (octet_length(attempt) <= 32),
    started_at timestamptz(3) NOT NULL,
    completed_at timestamptz(3),
    http_status bigint,
    result_id bigint,
    result_seq bigint,
    result_ref bigint,
    result_time timestamptz(3),
    problem_code text COLLATE "C" CONSTRAINT idem_problem_code_len CHECK (octet_length(problem_code) <= 32),
    errors text COLLATE "C" CONSTRAINT idem_errors_len CHECK (octet_length(errors) <= 65536),
    CONSTRAINT idem_pk PRIMARY KEY (id),
    CONSTRAINT idem_identity_id_idem_key_uq UNIQUE (identity_id, idem_key)
)

-- +stmt index idem_completed_at_ix idem_receipts(completed_at)
CREATE INDEX idem_completed_at_ix ON idem_receipts (completed_at)

-- +stmt table maintenance_lease(id,holder,expires_at)
CREATE TABLE maintenance_lease (
    id bigint NOT NULL CONSTRAINT mlease_id_ck CHECK (id = 1),
    holder text COLLATE "C" CONSTRAINT mlease_holder_len CHECK (octet_length(holder) <= 64),
    expires_at timestamptz(3) NOT NULL,
    CONSTRAINT mlease_pk PRIMARY KEY (id)
)

-- +stmt seed
INSERT INTO maintenance_lease (id, expires_at) VALUES (1, (SELECT clock_timestamp()))

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON lock_rows TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON counters TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON identities TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON server_tokens TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON scopes TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON credentials TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON credential_keys TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON reg_tokens TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON enroll_tokens TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON assertion_jtis TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON admin_refs TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON bootstrap_bindings TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON markers TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON shared_settings TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON channels TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON acl_identities TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON acl_groups TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON search_items TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON messages TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON message_metadata TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON tasks TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON task_revisions TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON task_revision_maps TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON task_revision_refs TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON memories TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON memory_revisions TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON memory_revision_maps TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON memory_revision_tags TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON sessions TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON subscriptions TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON cursors TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON batch_items TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON batch_channels TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON idem_receipts TO ${RUNTIME_ROLE}

-- +stmt grant
GRANT SELECT, INSERT, UPDATE, DELETE ON maintenance_lease TO ${RUNTIME_ROLE}
