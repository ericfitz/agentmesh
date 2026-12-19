-- +stmt index sess_unclosed_ix sessions(identity_id,closed_at,id)
CREATE INDEX sess_unclosed_ix ON sessions (identity_id, closed_at, id)
