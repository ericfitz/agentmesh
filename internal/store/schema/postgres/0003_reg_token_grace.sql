-- +stmt column reg_tokens.grace_until time
ALTER TABLE reg_tokens ADD COLUMN grace_until timestamptz(3)

-- +stmt index regt_grace_ix reg_tokens(identity_id,grace_until)
CREATE INDEX regt_grace_ix ON reg_tokens (identity_id, grace_until)
