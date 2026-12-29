-- +stmt table lock_rows(name)
CREATE TABLE lock_rows (
    name VARCHAR2(63 BYTE) NOT NULL,
    CONSTRAINT lock_rows_pk PRIMARY KEY (name)
)

-- +stmt seed
INSERT INTO lock_rows (name)
    SELECT 'bootstrap' FROM dual UNION ALL SELECT 'admins' FROM dual

-- +stmt table counters(name,value,last_created_at)
CREATE TABLE counters (
    name VARCHAR2(30 BYTE) NOT NULL,
    value NUMBER(16) NOT NULL,
    last_created_at TIMESTAMP(3) NOT NULL,
    CONSTRAINT counters_pk PRIMARY KEY (name)
)

-- +stmt seed
INSERT INTO counters (name, value, last_created_at)
    SELECT 'commit_order', 0, SYS_EXTRACT_UTC(SYSTIMESTAMP) FROM dual
    UNION ALL SELECT 'watch', 0, SYS_EXTRACT_UTC(SYSTIMESTAMP) FROM dual
    UNION ALL SELECT 'task_graph', 0, SYS_EXTRACT_UTC(SYSTIMESTAMP) FROM dual

-- +stmt table scopes(id,name,state,created_at,done_at,retired_at)
CREATE TABLE scopes (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    name VARCHAR2(63 BYTE) NOT NULL,
    state VARCHAR2(8 BYTE) NOT NULL CONSTRAINT sco_state_ck CHECK (state IN ('open', 'done', 'retired')),
    created_at TIMESTAMP(3) NOT NULL,
    done_at TIMESTAMP(3),
    retired_at TIMESTAMP(3),
    CONSTRAINT sco_pk PRIMARY KEY (id),
    CONSTRAINT sco_name_uq UNIQUE (name)
)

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
    CONSTRAINT identities_name_uq UNIQUE (name),
    CONSTRAINT identities_scope_fk FOREIGN KEY (scope_id) REFERENCES scopes (id),
    CONSTRAINT identities_admin_scope_ck CHECK (admin = 0 OR scope_id IS NULL)
)

-- +stmt index identities_scope_ix identities(scope_id)
CREATE INDEX identities_scope_ix ON identities (scope_id)

-- +stmt seed
INSERT INTO identities (name, kind, admin, created_at) VALUES ('server', 'server', 0, SYS_EXTRACT_UTC(SYSTIMESTAMP))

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

-- +stmt table credentials(id,identity_id,kind,secret_hash,created_at,revoked_at,live_identity_id)
CREATE TABLE credentials (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    identity_id NUMBER(16) NOT NULL CONSTRAINT cred_identity_id_fk REFERENCES identities (id),
    kind VARCHAR2(20 BYTE) NOT NULL CONSTRAINT cred_kind_ck CHECK (kind IN ('client_secret_basic', 'private_key_jwt')),
    secret_hash VARCHAR2(64 BYTE),
    created_at TIMESTAMP(3) NOT NULL,
    revoked_at TIMESTAMP(3),
    live_identity_id NUMBER(16),
    CONSTRAINT cred_pk PRIMARY KEY (id),
    CONSTRAINT cred_live_identity_id_uq UNIQUE (live_identity_id),
    CONSTRAINT cred_hash_ck CHECK ((kind = 'client_secret_basic' AND secret_hash IS NOT NULL) OR (kind <> 'client_secret_basic' AND secret_hash IS NULL)),
    CONSTRAINT cred_live_ck CHECK ((live_identity_id IS NULL AND revoked_at IS NOT NULL) OR (live_identity_id IS NOT NULL AND live_identity_id = identity_id AND revoked_at IS NULL))
)

-- +stmt index cred_identity_id_ix credentials(identity_id)
CREATE INDEX cred_identity_id_ix ON credentials (identity_id)

-- +stmt table credential_keys(id,credential_id,ordinal,kty,crv,alg,kid,x,y)
CREATE TABLE credential_keys (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    credential_id NUMBER(16) NOT NULL CONSTRAINT ckey_credential_id_fk REFERENCES credentials (id),
    ordinal NUMBER(16) NOT NULL CONSTRAINT ckey_ordinal_ck CHECK (ordinal BETWEEN 1 AND 10),
    kty VARCHAR2(8 BYTE) NOT NULL,
    crv VARCHAR2(16 BYTE) NOT NULL,
    alg VARCHAR2(8 BYTE) NOT NULL,
    kid VARCHAR2(128 BYTE),
    x VARCHAR2(128 BYTE) NOT NULL,
    y VARCHAR2(128 BYTE),
    CONSTRAINT ckey_pk PRIMARY KEY (id),
    CONSTRAINT ckey_credential_id_ordinal_uq UNIQUE (credential_id, ordinal)
)

-- +stmt table reg_tokens(id,identity_id,token_hash,created_at,revoked_at,live_identity_id,grace_until)
CREATE TABLE reg_tokens (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    identity_id NUMBER(16) NOT NULL CONSTRAINT regt_identity_id_fk REFERENCES identities (id),
    token_hash VARCHAR2(64 BYTE) NOT NULL,
    created_at TIMESTAMP(3) NOT NULL,
    revoked_at TIMESTAMP(3),
    live_identity_id NUMBER(16),
    grace_until TIMESTAMP(3),
    CONSTRAINT regt_pk PRIMARY KEY (id),
    CONSTRAINT regt_token_hash_uq UNIQUE (token_hash),
    CONSTRAINT regt_live_identity_id_uq UNIQUE (live_identity_id),
    CONSTRAINT regt_live_ck CHECK ((live_identity_id IS NULL AND revoked_at IS NOT NULL) OR (live_identity_id IS NOT NULL AND live_identity_id = identity_id AND revoked_at IS NULL))
)

-- +stmt index regt_grace_ix reg_tokens(identity_id,grace_until)
CREATE INDEX regt_grace_ix ON reg_tokens (identity_id, grace_until)

-- +stmt table enroll_tokens(id,token_hash,label,identity_name,identity_id,scope_id,uses_left,expires_at,created_at,replaces,revoked_at)
CREATE TABLE enroll_tokens (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    token_hash VARCHAR2(64 BYTE) NOT NULL,
    label VARCHAR2(63 BYTE),
    identity_name VARCHAR2(63 BYTE),
    identity_id NUMBER(16) CONSTRAINT enrt_identity_id_fk REFERENCES identities (id),
    scope_id NUMBER(16) CONSTRAINT enrt_scope_id_fk REFERENCES scopes (id),
    uses_left NUMBER(16) NOT NULL CONSTRAINT enrt_uses_left_ck CHECK (uses_left BETWEEN 0 AND 1000),
    expires_at TIMESTAMP(3) NOT NULL,
    created_at TIMESTAMP(3) NOT NULL,
    replaces NUMBER(1) NOT NULL CONSTRAINT enrt_replaces_ck CHECK (replaces IN (0, 1)),
    revoked_at TIMESTAMP(3),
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
    identity_id NUMBER(16) NOT NULL CONSTRAINT ajti_identity_id_fk REFERENCES identities (id),
    jti VARCHAR2(256 BYTE) NOT NULL,
    expires_at TIMESTAMP(3) NOT NULL,
    CONSTRAINT ajti_pk PRIMARY KEY (identity_id, jti)
)

-- +stmt index ajti_expires_at_ix assertion_jtis(expires_at)
CREATE INDEX ajti_expires_at_ix ON assertion_jtis (expires_at)

-- +stmt table admin_refs(id,identity_id,created_at)
CREATE TABLE admin_refs (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    identity_id NUMBER(16) NOT NULL CONSTRAINT admr_identity_id_fk REFERENCES identities (id),
    created_at TIMESTAMP(3) NOT NULL,
    CONSTRAINT admr_pk PRIMARY KEY (id),
    CONSTRAINT admr_identity_id_uq UNIQUE (identity_id)
)

-- +stmt table bootstrap_bindings(id,entry_kind,entry_name,object_id,created_at)
CREATE TABLE bootstrap_bindings (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    entry_kind VARCHAR2(20 BYTE) NOT NULL CONSTRAINT bind_entry_kind_ck CHECK (entry_kind IN ('identity', 'scope', 'channel', 'enroll_token')),
    entry_name VARCHAR2(256 BYTE) NOT NULL,
    object_id NUMBER(16) NOT NULL,
    created_at TIMESTAMP(3) NOT NULL,
    CONSTRAINT bind_pk PRIMARY KEY (id),
    CONSTRAINT bind_entry_kind_object_id_uq UNIQUE (entry_kind, object_id)
)

-- +stmt index bind_entry_kind_name_ix bootstrap_bindings(entry_kind,entry_name) unique
CREATE UNIQUE INDEX bind_entry_kind_name_ix ON bootstrap_bindings (entry_kind, entry_name)

-- +stmt table markers(name,created_at)
CREATE TABLE markers (
    name VARCHAR2(63 BYTE) NOT NULL,
    created_at TIMESTAMP(3) NOT NULL,
    CONSTRAINT mark_pk PRIMARY KEY (name)
)

-- +stmt table shared_settings(name,value,updated_at)
CREATE TABLE shared_settings (
    name VARCHAR2(63 BYTE) NOT NULL,
    value VARCHAR2(256 BYTE) NOT NULL,
    updated_at TIMESTAMP(3) NOT NULL,
    CONSTRAINT sset_pk PRIMARY KEY (name)
)

-- +stmt table channels(id,name,live_name,kind,scope_id,creator_id,owner_id,created_at,deleted_at,catchup_max_messages,chat_days,task_revision_days,memory_days,idle_days)
CREATE TABLE channels (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    name VARCHAR2(256 BYTE) NOT NULL,
    live_name VARCHAR2(256 BYTE),
    kind VARCHAR2(8 BYTE) NOT NULL CONSTRAINT chan_kind_ck CHECK (kind IN ('chat', 'tasks', 'memory', 'inbox')),
    scope_id NUMBER(16) CONSTRAINT chan_scope_id_fk REFERENCES scopes (id),
    creator_id NUMBER(16) CONSTRAINT chan_creator_id_fk REFERENCES identities (id),
    owner_id NUMBER(16) CONSTRAINT chan_owner_id_fk REFERENCES identities (id),
    created_at TIMESTAMP(3) NOT NULL,
    deleted_at TIMESTAMP(3),
    catchup_max_messages NUMBER(16) CONSTRAINT chan_catchup_max_messages_ck CHECK (catchup_max_messages BETWEEN 1 AND 10000),
    chat_days NUMBER(16) CONSTRAINT chan_chat_days_ck CHECK (chat_days BETWEEN 1 AND 36500),
    task_revision_days NUMBER(16) CONSTRAINT chan_task_revision_days_ck CHECK (task_revision_days BETWEEN 1 AND 36500),
    memory_days NUMBER(16) CONSTRAINT chan_memory_days_ck CHECK (memory_days BETWEEN 1 AND 36500),
    idle_days NUMBER(16) CONSTRAINT chan_idle_days_ck CHECK (idle_days BETWEEN 1 AND 36500),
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
    channel_id NUMBER(16) NOT NULL CONSTRAINT acli_channel_id_fk REFERENCES channels (id),
    identity_id NUMBER(16) NOT NULL CONSTRAINT acli_identity_id_fk REFERENCES identities (id),
    permissions NUMBER(16) NOT NULL CONSTRAINT acli_permissions_ck CHECK (permissions BETWEEN 1 AND 15),
    CONSTRAINT acli_pk PRIMARY KEY (channel_id, identity_id)
)

-- +stmt index acli_identity_id_ix acl_identities(identity_id)
CREATE INDEX acli_identity_id_ix ON acl_identities (identity_id)

-- +stmt table acl_groups(channel_id,group_name,permissions)
CREATE TABLE acl_groups (
    channel_id NUMBER(16) NOT NULL CONSTRAINT aclg_channel_id_fk REFERENCES channels (id),
    group_name VARCHAR2(16 BYTE) NOT NULL CONSTRAINT aclg_group_name_ck CHECK (group_name IN ('everyone', 'admins', 'humans')),
    permissions NUMBER(16) NOT NULL CONSTRAINT aclg_permissions_ck CHECK (permissions BETWEEN 1 AND 15),
    CONSTRAINT aclg_pk PRIMARY KEY (channel_id, group_name)
)

-- +stmt table search_items(id,words)
CREATE TABLE search_items (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    words CLOB NOT NULL,
    CONSTRAINT sitem_pk PRIMARY KEY (id)
)

-- +stmt index sitem_words_ix search_items(words) text
CREATE INDEX sitem_words_ix ON search_items (words)
    INDEXTYPE IS CTXSYS.CONTEXT
    PARAMETERS ('WORDLIST agentmesh_words STOPLIST CTXSYS.EMPTY_STOPLIST MAINTENANCE MANUAL TRANSACTIONAL SYNC (EVERY "FREQ=MINUTELY")')

-- +stmt table messages(seq,channel_id,sender_id,sender_kind,session_id,display_name,created_at,msg_type,subject,content,reply_to,thread_root,redacted,size_bytes,task_id,task_revision,memory_id,memory_revision,search_id,detail)
CREATE TABLE messages (
    seq NUMBER(16) NOT NULL,
    channel_id NUMBER(16) NOT NULL CONSTRAINT msg_channel_id_fk REFERENCES channels (id),
    sender_id NUMBER(16) NOT NULL CONSTRAINT msg_sender_id_fk REFERENCES identities (id),
    sender_kind VARCHAR2(8 BYTE) NOT NULL CONSTRAINT msg_sender_kind_ck CHECK (sender_kind IN ('agent', 'human', 'server')),
    session_id NUMBER(16),
    display_name VARCHAR2(200 BYTE),
    created_at TIMESTAMP(3) NOT NULL,
    msg_type VARCHAR2(12 BYTE) NOT NULL CONSTRAINT msg_msg_type_ck CHECK (msg_type IN ('chat', 'task', 'memory', 'acl_change', 'notice')),
    subject VARCHAR2(200 BYTE),
    content CLOB,
    reply_to NUMBER(16),
    thread_root NUMBER(16) NOT NULL,
    redacted NUMBER(1) NOT NULL CONSTRAINT msg_redacted_ck CHECK (redacted IN (0, 1)),
    size_bytes NUMBER(16) NOT NULL CONSTRAINT msg_size_bytes_ck CHECK (size_bytes >= 1),
    task_id NUMBER(16),
    task_revision NUMBER(16),
    memory_id NUMBER(16),
    memory_revision NUMBER(16),
    search_id NUMBER(16) CONSTRAINT msg_search_fk REFERENCES search_items (id) DEFERRABLE INITIALLY DEFERRED,
    detail CLOB,
    CONSTRAINT msg_pk PRIMARY KEY (seq),
    CONSTRAINT msg_content_ck CHECK ((content IS NOT NULL AND msg_type = 'chat' AND redacted = 0) OR (content IS NULL AND (msg_type <> 'chat' OR redacted = 1))),
    CONSTRAINT msg_task_ck CHECK ((msg_type = 'task' AND task_id IS NOT NULL AND task_revision IS NOT NULL) OR (msg_type <> 'task' AND task_id IS NULL AND task_revision IS NULL)),
    CONSTRAINT msg_memory_ck CHECK ((msg_type = 'memory' AND memory_id IS NOT NULL AND memory_revision IS NOT NULL) OR (msg_type <> 'memory' AND memory_id IS NULL AND memory_revision IS NULL)),
    CONSTRAINT msg_detail_ck CHECK ((detail IS NOT NULL AND msg_type IN ('acl_change', 'notice')) OR (detail IS NULL AND msg_type NOT IN ('acl_change', 'notice'))),
    CONSTRAINT msg_search_uq UNIQUE (search_id),
    CONSTRAINT msg_redacted_subject_ck CHECK (redacted = 0 OR subject IS NULL),
    CONSTRAINT msg_search_ck CHECK (search_id IS NULL OR (msg_type = 'chat' AND redacted = 0))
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
    seq NUMBER(16) NOT NULL CONSTRAINT mmeta_seq_fk REFERENCES messages (seq),
    meta_key VARCHAR2(64 BYTE) NOT NULL,
    meta_value VARCHAR2(1024 BYTE) NOT NULL,
    CONSTRAINT mmeta_pk PRIMARY KEY (seq, meta_key)
)

-- +stmt table tasks(id,channel_id,revision,is_comment,parent_id,rank_key,status,owner_id,priority,leased_until,deferred,deferred_until,search_id)
CREATE TABLE tasks (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991 ORDER),
    channel_id NUMBER(16) NOT NULL CONSTRAINT task_channel_id_fk REFERENCES channels (id),
    revision NUMBER(16) NOT NULL CONSTRAINT task_revision_ck CHECK (revision >= 1),
    is_comment NUMBER(1) NOT NULL CONSTRAINT task_is_comment_ck CHECK (is_comment IN (0, 1)),
    parent_id NUMBER(16),
    rank_key VARCHAR2(64 BYTE),
    status VARCHAR2(12 BYTE) CONSTRAINT task_status_ck CHECK (status IN ('pending', 'in_progress', 'completed', 'rejected')),
    owner_id NUMBER(16) CONSTRAINT task_owner_id_fk REFERENCES identities (id),
    priority NUMBER(16) CONSTRAINT task_priority_ck CHECK (priority BETWEEN 0 AND 4),
    leased_until TIMESTAMP(3),
    deferred NUMBER(1) NOT NULL CONSTRAINT task_deferred_ck CHECK (deferred IN (0, 1)),
    deferred_until TIMESTAMP(3),
    search_id NUMBER(16) NOT NULL CONSTRAINT task_search_fk REFERENCES search_items (id) DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT task_pk PRIMARY KEY (id),
    CONSTRAINT task_parent_id_fk FOREIGN KEY (parent_id) REFERENCES tasks (id),
    CONSTRAINT task_comment_ck CHECK ((is_comment = 0 AND status IS NOT NULL AND rank_key IS NOT NULL) OR (is_comment = 1 AND parent_id IS NOT NULL AND status IS NULL AND rank_key IS NULL AND owner_id IS NULL AND priority IS NULL AND leased_until IS NULL)),
    CONSTRAINT task_owner_ck CHECK (status <> 'in_progress' OR owner_id IS NOT NULL),
    CONSTRAINT task_lease_ck CHECK (leased_until IS NULL OR status = 'in_progress'),
    CONSTRAINT task_deferral_ck CHECK ((deferred = 0 AND deferred_until IS NULL) OR (status IS NOT NULL AND status = 'pending' AND (deferred = 0 OR deferred_until IS NULL))),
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
    task_id NUMBER(16) NOT NULL CONSTRAINT trev_task_id_fk REFERENCES tasks (id),
    revision NUMBER(16) NOT NULL CONSTRAINT trev_revision_ck CHECK (revision >= 1),
    subject VARCHAR2(200 BYTE) NOT NULL,
    description CLOB,
    size_bytes NUMBER(16) NOT NULL CONSTRAINT trev_size_bytes_ck CHECK (size_bytes >= 1),
    status VARCHAR2(12 BYTE),
    owner_id NUMBER(16),
    priority NUMBER(16),
    rank_key VARCHAR2(64 BYTE),
    parent_id NUMBER(16),
    leased_until TIMESTAMP(3),
    reclaimed_from NUMBER(16),
    reclaimed_at TIMESTAMP(3),
    deferred NUMBER(1) NOT NULL CONSTRAINT trev_deferred_ck CHECK (deferred IN (0, 1)),
    deferred_until TIMESTAMP(3),
    CONSTRAINT trev_pk PRIMARY KEY (task_id, revision)
)

-- +stmt table task_revision_maps(task_id,revision,map_kind,map_key,map_value)
CREATE TABLE task_revision_maps (
    task_id NUMBER(16) NOT NULL,
    revision NUMBER(16) NOT NULL,
    map_kind VARCHAR2(8 BYTE) NOT NULL CONSTRAINT trmap_map_kind_ck CHECK (map_kind IN ('metadata', 'context')),
    map_key VARCHAR2(64 BYTE) NOT NULL,
    map_value VARCHAR2(1024 BYTE) NOT NULL,
    CONSTRAINT trmap_pk PRIMARY KEY (task_id, revision, map_kind, map_key),
    CONSTRAINT trmap_revision_fk FOREIGN KEY (task_id, revision) REFERENCES task_revisions (task_id, revision)
)

-- +stmt table task_revision_refs(task_id,revision,ordinal,ref_type,target_id)
CREATE TABLE task_revision_refs (
    task_id NUMBER(16) NOT NULL,
    revision NUMBER(16) NOT NULL,
    ordinal NUMBER(16) NOT NULL CONSTRAINT trref_ordinal_ck CHECK (ordinal >= 1),
    ref_type VARCHAR2(12 BYTE) NOT NULL CONSTRAINT trref_ref_type_ck CHECK (ref_type IN ('blocked_by', 'relates_to', 'duplicates', 'supersedes')),
    target_id NUMBER(16) NOT NULL,
    CONSTRAINT trref_pk PRIMARY KEY (task_id, revision, ordinal),
    CONSTRAINT trref_revision_fk FOREIGN KEY (task_id, revision) REFERENCES task_revisions (task_id, revision)
)

-- +stmt index trref_target_id_ix task_revision_refs(target_id)
CREATE INDEX trref_target_id_ix ON task_revision_refs (target_id)

-- +stmt table memories(id,channel_id,revision,accessed_at,search_id,pruned,served_count,used_count,used_at,grace_start,grace_served,flagged_at,flagged_served)
CREATE TABLE memories (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    channel_id NUMBER(16) NOT NULL CONSTRAINT mem_channel_id_fk REFERENCES channels (id),
    revision NUMBER(16) NOT NULL CONSTRAINT mem_revision_ck CHECK (revision >= 1),
    accessed_at TIMESTAMP(3) NOT NULL,
    search_id NUMBER(16) NOT NULL CONSTRAINT mem_search_fk REFERENCES search_items (id) DEFERRABLE INITIALLY DEFERRED,
    pruned NUMBER(1) NOT NULL CONSTRAINT mem_pruned_ck CHECK (pruned IN (0, 1)),
    served_count NUMBER(16) NOT NULL,
    used_count NUMBER(16) NOT NULL,
    used_at TIMESTAMP(3),
    grace_start TIMESTAMP(3) NOT NULL,
    grace_served NUMBER(16) NOT NULL,
    flagged_at TIMESTAMP(3),
    flagged_served NUMBER(16),
    CONSTRAINT mem_pk PRIMARY KEY (id),
    CONSTRAINT mem_search_uq UNIQUE (search_id),
    CONSTRAINT mem_flag_ck CHECK ((flagged_at IS NULL AND flagged_served IS NULL) OR (flagged_at IS NOT NULL AND flagged_served IS NOT NULL))
)

-- +stmt index mem_channel_id_ix memories(channel_id)
CREATE INDEX mem_channel_id_ix ON memories (channel_id)

-- +stmt table memory_revisions(memory_id,revision,subject,content,size_bytes)
CREATE TABLE memory_revisions (
    memory_id NUMBER(16) NOT NULL CONSTRAINT mrev_memory_id_fk REFERENCES memories (id),
    revision NUMBER(16) NOT NULL CONSTRAINT mrev_revision_ck CHECK (revision >= 1),
    subject VARCHAR2(200 BYTE),
    content CLOB NOT NULL,
    size_bytes NUMBER(16) NOT NULL CONSTRAINT mrev_size_bytes_ck CHECK (size_bytes >= 1),
    CONSTRAINT mrev_pk PRIMARY KEY (memory_id, revision)
)

-- +stmt table memory_revision_maps(memory_id,revision,map_kind,map_key,map_value)
CREATE TABLE memory_revision_maps (
    memory_id NUMBER(16) NOT NULL,
    revision NUMBER(16) NOT NULL,
    map_kind VARCHAR2(8 BYTE) NOT NULL CONSTRAINT mrmap_map_kind_ck CHECK (map_kind IN ('metadata', 'context')),
    map_key VARCHAR2(64 BYTE) NOT NULL,
    map_value VARCHAR2(1024 BYTE) NOT NULL,
    CONSTRAINT mrmap_pk PRIMARY KEY (memory_id, revision, map_kind, map_key),
    CONSTRAINT mrmap_revision_fk FOREIGN KEY (memory_id, revision) REFERENCES memory_revisions (memory_id, revision)
)

-- +stmt table memory_revision_tags(memory_id,revision,tag)
CREATE TABLE memory_revision_tags (
    memory_id NUMBER(16) NOT NULL,
    revision NUMBER(16) NOT NULL,
    tag VARCHAR2(32 BYTE) NOT NULL,
    CONSTRAINT mrtag_pk PRIMARY KEY (memory_id, revision, tag),
    CONSTRAINT mrtag_revision_fk FOREIGN KEY (memory_id, revision) REFERENCES memory_revisions (memory_id, revision)
)

-- +stmt table sessions(id,identity_id,display_name,hint,resume_hash,opened_at,lease_expires_at,closed_at,next_batch_no,last_acked_batch,pending_batch_no,watch_generation)
CREATE TABLE sessions (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    identity_id NUMBER(16) NOT NULL CONSTRAINT sess_identity_id_fk REFERENCES identities (id),
    display_name VARCHAR2(200 BYTE) NOT NULL,
    hint VARCHAR2(63 BYTE),
    resume_hash VARCHAR2(64 BYTE) NOT NULL,
    opened_at TIMESTAMP(3) NOT NULL,
    lease_expires_at TIMESTAMP(3) NOT NULL,
    closed_at TIMESTAMP(3),
    next_batch_no NUMBER(16) NOT NULL,
    last_acked_batch NUMBER(16) NOT NULL,
    pending_batch_no NUMBER(16),
    watch_generation NUMBER(16) NOT NULL,
    CONSTRAINT sess_pk PRIMARY KEY (id),
    CONSTRAINT sess_resume_hash_uq UNIQUE (resume_hash)
)

-- +stmt index sess_unclosed_ix sessions(identity_id,closed_at,id)
CREATE INDEX sess_unclosed_ix ON sessions (identity_id, closed_at, id)

-- +stmt table subscriptions(id,identity_id,channel_id,created_at,start_seq,acked_seq)
CREATE TABLE subscriptions (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    identity_id NUMBER(16) NOT NULL CONSTRAINT subs_identity_id_fk REFERENCES identities (id),
    channel_id NUMBER(16) NOT NULL CONSTRAINT subs_channel_id_fk REFERENCES channels (id),
    created_at TIMESTAMP(3) NOT NULL,
    start_seq NUMBER(16) NOT NULL,
    acked_seq NUMBER(16),
    CONSTRAINT subs_pk PRIMARY KEY (id),
    CONSTRAINT subs_identity_id_channel_id_uq UNIQUE (identity_id, channel_id)
)

-- +stmt index subs_channel_id_ix subscriptions(channel_id)
CREATE INDEX subs_channel_id_ix ON subscriptions (channel_id)

-- +stmt table cursors(session_id,subscription_id,seq,gap_from_seq)
CREATE TABLE cursors (
    session_id NUMBER(16) NOT NULL CONSTRAINT curs_session_id_fk REFERENCES sessions (id),
    subscription_id NUMBER(16) NOT NULL CONSTRAINT curs_subscription_id_fk REFERENCES subscriptions (id),
    seq NUMBER(16) NOT NULL,
    gap_from_seq NUMBER(16),
    CONSTRAINT curs_pk PRIMARY KEY (session_id, subscription_id)
)

-- +stmt index curs_subscription_id_ix cursors(subscription_id)
CREATE INDEX curs_subscription_id_ix ON cursors (subscription_id)

-- +stmt table batch_items(session_id,seq,channel_id)
CREATE TABLE batch_items (
    session_id NUMBER(16) NOT NULL CONSTRAINT bitm_session_id_fk REFERENCES sessions (id),
    seq NUMBER(16) NOT NULL,
    channel_id NUMBER(16) NOT NULL,
    CONSTRAINT bitm_pk PRIMARY KEY (session_id, seq)
)

-- +stmt table batch_channels(session_id,subscription_id,channel_id,end_seq,held_below_seq,gap_from_seq,gap_to_seq,gap_reason)
CREATE TABLE batch_channels (
    session_id NUMBER(16) NOT NULL CONSTRAINT bchn_session_id_fk REFERENCES sessions (id),
    subscription_id NUMBER(16) NOT NULL,
    channel_id NUMBER(16) NOT NULL,
    end_seq NUMBER(16) NOT NULL,
    held_below_seq NUMBER(16),
    gap_from_seq NUMBER(16),
    gap_to_seq NUMBER(16),
    gap_reason VARCHAR2(12 BYTE) CONSTRAINT bchn_gap_reason_ck CHECK (gap_reason IN ('retention', 'catch_up')),
    CONSTRAINT bchn_pk PRIMARY KEY (session_id, subscription_id)
)

-- +stmt table idem_receipts(id,identity_id,idem_key,operation,request_hash,attempt,started_at,completed_at,http_status,result_id,result_seq,result_ref,result_time,problem_code,errors)
CREATE TABLE idem_receipts (
    id NUMBER(16) GENERATED ALWAYS AS IDENTITY (MAXVALUE 9007199254740991),
    identity_id NUMBER(16) NOT NULL CONSTRAINT idem_identity_id_fk REFERENCES identities (id),
    idem_key VARCHAR2(128 BYTE) NOT NULL,
    operation VARCHAR2(40 BYTE) NOT NULL,
    request_hash VARCHAR2(64 BYTE) NOT NULL,
    attempt VARCHAR2(32 BYTE) NOT NULL,
    started_at TIMESTAMP(3) NOT NULL,
    completed_at TIMESTAMP(3),
    http_status NUMBER(16),
    result_id NUMBER(16),
    result_seq NUMBER(16),
    result_ref NUMBER(16),
    result_time TIMESTAMP(3),
    problem_code VARCHAR2(32 BYTE),
    errors CLOB,
    CONSTRAINT idem_pk PRIMARY KEY (id),
    CONSTRAINT idem_identity_id_idem_key_uq UNIQUE (identity_id, idem_key)
)

-- +stmt index idem_completed_at_ix idem_receipts(completed_at)
CREATE INDEX idem_completed_at_ix ON idem_receipts (completed_at)

-- +stmt table maintenance_lease(id,holder,expires_at)
CREATE TABLE maintenance_lease (
    id NUMBER(16) NOT NULL CONSTRAINT mlease_id_ck CHECK (id = 1),
    holder VARCHAR2(64 BYTE),
    expires_at TIMESTAMP(3) NOT NULL,
    CONSTRAINT mlease_pk PRIMARY KEY (id)
)

-- +stmt seed
INSERT INTO maintenance_lease (id, expires_at) VALUES (1, SYS_EXTRACT_UTC(SYSTIMESTAMP))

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
