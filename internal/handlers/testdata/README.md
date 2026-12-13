# Guard fixtures

`guard/<name>` each break one rule of the handlers guard; `TestHandlers_Guard_Fixtures`
asserts the rule by name (`pass` and `pass_list_and_open_rows` must pass). Every fixture
type-checks, so it fails for its rule and not for a typo.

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
| `principal_admin`, `principal_scope`, `principal_embedded` | guard rule principal-field | still the guard: the accessors Admin and ScopeID exist, so the guard bans them by object |

`origins/unwalked` is a Server that embeds a type from a package the guard does not walk;
`TestHandlers_Guard_ServerMethodOrigins_Negative` shows go/types names that package.

`ctorscan` and `modscan` are scanner fixtures for the module-wide tests
(`TestModule_ConstructorsOnlyInAllowedPackages`, `TestModule_OnlyAccessUsesFactsAndEffective`).
