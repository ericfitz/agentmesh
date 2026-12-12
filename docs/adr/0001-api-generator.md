# ADR 0001: API server generator

- Status: accepted
- Date: 2026-12-07

## Context

The API is defined first in `api/openapi.yaml` (OpenAPI 3.1, 70 path operations and one webhook). The server needs typed request and response handling generated from that document, so the code cannot drift from the contract.

## Decision

Generate the server with oapi-codegen's strict server over `net/http` and the standard library router (`std-http-server`, `strict-server`, `models`, `embedded-spec`; configuration in `api/oapi-codegen.yaml`, output `internal/api/api.gen.go`). The generator is a tool dependency of `tools.mod`, run through `go tool -modfile=tools.mod`, and its version is the one `tools.mod` records (verified by `tools.sum`). `make generate-check` fails when the committed output differs from a fresh generation. Generated code is never edited by hand.

## What was checked

With oapi-codegen v2.9.0, kin-openapi v0.153.0 and Go 1.27.4, on the document as changed by the `not_implemented` (501) contract change:

- All 70 operations generate: `StrictServerInterface` has 70 methods, one per operation (`internal/api/spec_test.go`, `TestEveryOperationGenerated`). The generated method names differ in case from the contract's operationIds (`CreateChannel` for `createChannel`), so the test maps each operation by path and method to exactly one generated method and keys the result by the operationId exactly as the contract writes it; code that looks up an operation uses that exact operationId, never the generated name. The embedded spec returned by `GetSwagger()` carries the generator's rewritten (upper-case) operationIds, so exact operationIds come from `api/openapi.yaml`, not from the embedded copy. At runtime they come from `internal/api/operation_ids.gen.go`, written by `go generate` (`internal/api/genids`) from `api/openapi.yaml` and covered by `make generate-check`: `OperationID(method, path)` maps an upper-case method and a path template to the exact operationId, and `OperationIDs()` lists them all. Later tasks use this table for operationIds, never `GetSwagger()`. `TestOperationIDTable` asserts that the table agrees with the generated routes for all 70 operations and that each generated method name is the operationId with its first letter in upper case.
- The output compiles (including `CGO_ENABLED=0 GOOS=linux`) and `go vet` is clean, with no hand edit.
- kin-openapi loads the embedded document and validates it (`TestSpecLoads`).
- `openapi3filter.ValidateRequest` refuses an unknown member in a `createChannel` request body, naming the member.

## What the generator does not do

- It does not refuse unknown members, normalize values, or validate bounds; request validation is a separate layer (Task 17).
- It does not generate the webhook; the webhook's sender is written by hand against the document.

## Rule for replacing it

Keep oapi-codegen while every operation generates, compiles and vets clean with no hand edit of generated code. If a contract change breaks that, the generator is replaced (or the change reworked) by a new ADR that supersedes this one; generated output is never patched.
