# Guard fixtures

`sealed/<name>` are the security review's probes that the compiler now refuses (ADR 0005
Decision 30: the access types have unexported fields). They no longer reach the guard:
`TestHandlers_Sealed_NoLongerCompile` asserts that each fails to type-check, with the
expected error and no other. A fixture that starts to compile means a type was unsealed. The test matches the
text of go/types error messages, so a Go upgrade that rewords one fails it: update the
expected text then, after checking the fixture still fails for the same reason.

| Probe | Was | Now |
| --- | --- | --- |
| `view_literal_principal`, `view_literal_decision`, `view_literal_channel` | guard rule view-literal | does not compile (unknown field) |
| `entry_permissions_key`, `entry_positional` | guard rule permission-bit | does not compile (unknown field, unexported field) |
| `principal_convert`, `principal_convert_to` | guard rule principal-convert | does not compile (unexported field, no conversion) |
