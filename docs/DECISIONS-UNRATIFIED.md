# Defaults not ruled on yet

Defaults an agent chose instead of asking. Eric confirms or overrules each; a ruled line moves to an ADR and is deleted here.

- The start check of the Oracle text index also requires its empty stoplist, `TRANSACTIONAL` and a valid status, not only the lexer and prefix settings (2026-12-31)
- It reads the names of the index's preferences, not their attributes, which only the schema owner can see (2026-12-31)
- After any `ALTER INDEX ... REBUILD PARAMETERS` the server may refuse to start until the index is recreated, also after a harmless one (2026-12-31)
- The host commands that open the store as the runtime user, such as retiring an identity, refuse too until the index is repaired (2026-12-31)
