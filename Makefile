# Done gate: make check.
#
# Concurrent runs: two `make check` runs in one tree are not supported. They share
# bin/govulncheck, .local/test-out/unit.json, .local/generate-check/ and
# internal/api/api.gen.go (which generate-check regenerates and puts back), so
# one run can read the other's half-written files and fail or report the other's
# results. Run one at a time, or use a separate worktree per run.
SHELL := /bin/bash
TAGS := store,apitest
TEST_OUT := .local/test-out
TOOLS := github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen golang.org/x/vuln/cmd/govulncheck gotest.tools/gotestsum

# Files changed on this branch, in the working tree, and untracked; override with CHANGED=...
# Without origin/main the branch's base is unknown: the targets that use CHANGED
# fail naming it rather than silently narrowing the selection.
ifeq ($(origin CHANGED),undefined)
ifneq ($(filter check selected selected-print,$(or $(MAKECMDGOALS),check)),)
MERGE_BASE := $(shell git merge-base HEAD origin/main 2>/dev/null)
ifeq ($(MERGE_BASE),)
$(error cannot compute CHANGED: no merge base with origin/main; run git fetch origin, or pass CHANGED=...)
endif
CHANGED_RAW := $(shell { git diff --name-only $(MERGE_BASE) && git diff --name-only HEAD && git ls-files --others --exclude-standard; } 2>/dev/null && echo CHANGED-OK)
ifeq ($(filter CHANGED-OK,$(CHANGED_RAW)),)
$(error cannot compute CHANGED: git diff or git ls-files failed; pass CHANGED=... or fix the repository)
endif
CHANGED := $(sort $(filter-out CHANGED-OK,$(CHANGED_RAW)))
endif
endif

# The store row: a change only under internal/store/tokens/ runs that package
# alone (store-test-tokens); any other store path runs the whole suite.
STORE_CHANGED := $(filter internal/store/% internal/access/% internal/secret/% tools/dbreset/% tools/adbsetup/% tools/pgscram/% deploy/compose.yaml scripts/dev-db.sh go.mod go.sum,$(CHANGED))
STORE_SUITE := $(if $(STORE_CHANGED),$(if $(filter-out internal/store/tokens/%,$(STORE_CHANGED)),store-test,store-test-tokens))

# The API row: the HTTP chain, its packages, the store under it and the
# suite run api-test (Postgres unless AGENTMESH_API_ENGINE says otherwise).
API_CHANGED := $(filter api/% internal/store/% internal/api/% internal/middleware/% internal/httpserver/% internal/problem/% internal/opmeta/% internal/ratelimit/% internal/handlers/% internal/access/% internal/secret/% internal/config/% internal/apitest/% cmd/%,$(CHANGED))

# Selection map: one line per row, changed paths -> suite.
SELECTED := $(sort \
	$(if $(filter scripts/% Makefile,$(CHANGED)),scripts-test) \
	$(STORE_SUITE) \
	$(if $(API_CHANGED),api-test) \
	$(if $(filter deploy/Dockerfile,$(CHANGED)),image) \
)

.PHONY: check lint generate generate-check unit vuln scripts-test image dev-up dev-down dev-up-test preflight store-test store-test-tokens api-test api-test-postgres api-test-oracle db-reset selected selected-print

check: lint generate-check unit vuln selected

lint:
	scripts/check-tools.sh make golangci-lint vacuum shellcheck
	golangci-lint run --build-tags $(TAGS) ./...
	vacuum lint -r api/vacuum-ruleset.yaml -n info api/openapi.yaml
	shellcheck scripts/*.sh scripts/tests/*.sh scripts/tests/fake-oci
	scripts/public-scan.sh

generate:
	go generate ./internal/api/...

# Regenerates and compares with the working file, committed or not, then puts
# the working file back, so the check changes nothing.
GEN := internal/api/api.gen.go internal/api/operation_ids.gen.go
GEN_SAVED := .local/generate-check
generate-check:
	@mkdir -p $(GEN_SAVED)
	@for f in $(GEN); do cp "$$f" "$(GEN_SAVED)/$$(basename "$$f")"; done
	@restore() { for f in $(GEN); do cp "$(GEN_SAVED)/$$(basename "$$f")" "$$f"; done; }; \
	if ! go generate ./internal/api/...; then restore; exit 1; fi; \
	stale=""; for f in $(GEN); do cmp -s "$(GEN_SAVED)/$$(basename "$$f")" "$$f" || stale="$$stale $$f"; done; \
	if [[ -z $$stale ]]; then echo "generate-check: generated files are up to date"; \
	else restore; echo "generate-check: stale:$$stale; run make generate" >&2; exit 1; fi

unit:
	go mod verify
	go mod verify -modfile=tools.mod
	CGO_ENABLED=0 GOOS=linux go build ./...
	go vet -tags $(TAGS) ./...
	@mkdir -p $(TEST_OUT)
	go tool -modfile=tools.mod gotestsum --format pkgname-and-test-fails --jsonfile $(TEST_OUT)/unit.json -- ./...

vuln:
	go build -modfile=tools.mod -o bin/govulncheck golang.org/x/vuln/cmd/govulncheck
	GOOS=linux bin/govulncheck -tags $(TAGS) ./...
	@# govulncheck has no -modfile; the tools of tools.mod are built and scanned as binaries.
	go build -modfile=tools.mod -o bin/tools/ $(TOOLS)
	@set -e; for b in bin/tools/*; do echo "govulncheck $$b"; bin/govulncheck -mode=binary "$$b"; done

scripts-test:
	@set -e; for t in scripts/tests/*.test.sh; do echo "== $$t"; bash "$$t"; done

# The server image, agentmesh-server:dev (deploy/Dockerfile; the context
# excludes .local/ and .git/ through .dockerignore).
# Docker is reached through the same endpoint pinning as the scripts: a local
# unix socket only, never a remote DOCKER_HOST or context.
image:
	. scripts/docker-endpoint.sh && pin_docker_endpoint && docker build -f deploy/Dockerfile -t agentmesh-server:dev .

# The local stack (compose project agentmesh-dev): the server with TLS at
# https://localhost:8421. dev-down keeps the database volume; run
# scripts/dev-down.sh --purge to remove it. dev-up passes nothing to
# scripts/dev-up.sh; run it directly for --take-over.
dev-up:
	scripts/dev-up.sh

dev-down:
	scripts/dev-down.sh

# The smoke test of the real local stack (builds, starts and cycles it, then
# leaves it up). It is not in scripts-test: Task 24's release-check calls it.
dev-up-test:
	bash scripts/tests/dev-up.smoke.sh

# The store suite on the engines AGENTMESH_TEST_ENGINES selects (default both).
# Only the selected engines' keys are loaded. The run fails if any file under
# $(TEST_OUT) holds a loaded key's value or the test sentinel password.
STORE_PKGS ?= ./internal/store/... ./tools/...
export AGENTMESH_TEST_ENGINES ?= postgres,oracle
comma := ,
STORE_ENGINES := $(subst $(comma), ,$(AGENTMESH_TEST_ENGINES))
STORE_KEYS = $(if $(filter postgres,$(STORE_ENGINES)),AGENTMESH_TEST_PG_PW) $(if $(filter oracle,$(STORE_ENGINES)),AGENTMESH_TEST_ADB_PW)
# The test databases are reachable: the bound ADB is checked and started when
# oracle is selected, and the local database is brought up when postgres is.
preflight:
	scripts/test-preflight.sh

# Drops the selected engines' stale runs (older than storetest.StaleAfter), or
# one run with RUN=<run id>. RUN reaches scripts/db-reset.sh only through the
# environment, never in the recipe's text; the script checks it before the
# preflight and before any key is loaded.
# RUN is taken unexpanded ($(value RUN)), from the command line or the
# environment; a RUN that is given at all, even empty, is checked as a run id
# and never turns into a stale sweep.
# make would export RUN itself to every recipe, expanding it: it never is.
# Its origin is read first (unexport makes it "file").
# The DB_RESET_* variables are internal: override makes them win over the
# command line, the environment and -e. They are simple variables, so the
# export passes RUN's text unexpanded. GNU Make 3.81 cannot combine override
# and export on a target-specific variable, so they are global: they reach
# every recipe's environment, only scripts/db-reset.sh reads them, and
# store-test's sweep line clears them (env -u) before it runs that script.
override DB_RESET_RUN_ORIGIN := $(origin RUN)
unexport RUN
override DB_RESET_RUN := $(value RUN)
override DB_RESET_RUN_GIVEN := $(if $(filter undefined,$(DB_RESET_RUN_ORIGIN)),,1)
export DB_RESET_RUN DB_RESET_RUN_GIVEN
db-reset:
	scripts/db-reset.sh

# A run that died is finished by the next: the stale sweep runs first.
# -timeout 30m: the applier's package alone takes about 10 minutes on the ADB,
# go test's default package timeout.
store-test: preflight
	@$(if $(strip $(STORE_KEYS)),:,echo "store-test: AGENTMESH_TEST_ENGINES selects no known engine" >&2; exit 1)
	env -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN scripts/db-reset.sh --no-preflight
	@mkdir -p $(TEST_OUT)
	TZ=Asia/Kolkata scripts/with-keys.sh --scan $(TEST_OUT) $(strip $(STORE_KEYS)) -- \
		go tool -modfile=tools.mod gotestsum --format pkgname-and-test-fails --jsonfile $(TEST_OUT)/store.json -- \
		-tags store -p 1 -timeout 30m $(STORE_PKGS)
	@# grep exits 0 on a hit and 2 or more on an error: both fail the target.
	@rc=0; grep -rlF -e 'SENTINEL-pw-7f3a' -e 'SENTINELpw7f3aSENTINELpw' $(TEST_OUT) || rc=$$?; \
	if [[ $$rc -eq 0 ]]; then echo "store-test: the files above hold a test sentinel password" >&2; exit 1; \
	elif [[ $$rc -ne 1 ]]; then echo "store-test: the sentinel scan of $(TEST_OUT) failed (grep exit $$rc)" >&2; exit 1; fi

# store-test with the tokens package alone: the same recipe, so its sweep,
# preflight, --scan and sentinel check are not written twice.
store-test-tokens:
	$(MAKE) store-test STORE_PKGS=./internal/store/tokens/...

# The API integration suite on one engine, AGENTMESH_API_ENGINE (default
# postgres). The selector is taken unexpanded ($(value), as RUN is above),
# checked in the shell as quoted data before anything runs, and only then
# mapped to one of two fixed targets, whose engine and key are literal. Only
# that engine is selected for storetest, so only its key is loaded; the stale
# sweep, TZ and the sentinel check are store-test's. ./cmd/... joins once
# cmd/ exists (Task 21).
# An absent selector means postgres; one given empty is refused like any
# other value that is not an engine.
override API_ENGINE_GIVEN := $(value AGENTMESH_API_ENGINE)
override API_ENGINE_SET := $(if $(filter undefined,$(origin AGENTMESH_API_ENGINE)),,1)
unexport AGENTMESH_API_ENGINE
export API_ENGINE_GIVEN API_ENGINE_SET
api-test:
	@if [[ -n "$${API_ENGINE_SET}" ]]; then engine="$${API_ENGINE_GIVEN}"; else engine=postgres; fi; \
	case "$$engine" in \
	postgres) exec $(MAKE) --no-print-directory api-test-postgres ;; \
	oracle) exec $(MAKE) --no-print-directory api-test-oracle ;; \
	*) printf "api-test: AGENTMESH_API_ENGINE is '%s', want postgres or oracle\n" "$$engine" >&2; exit 1 ;; \
	esac

API_GOTEST = go tool -modfile=tools.mod gotestsum --format pkgname-and-test-fails --jsonfile $(TEST_OUT)/api.json -- \
	-tags apitest -p 1 -timeout 30m ./internal/apitest/... $(if $(wildcard cmd),./cmd/...)
# grep exits 0 on a hit and 2 or more on an error: both fail the target.
API_SENTINEL = rc=0; grep -rlF -e 'SENTINEL-pw-7f3a' -e 'SENTINELpw7f3aSENTINELpw' $(TEST_OUT) || rc=$$?; \
	if [[ $$rc -eq 0 ]]; then echo "api-test: the files above hold a test sentinel password" >&2; exit 1; \
	elif [[ $$rc -ne 1 ]]; then echo "api-test: the sentinel scan of $(TEST_OUT) failed (grep exit $$rc)" >&2; exit 1; fi

api-test-postgres:
	scripts/dev-db.sh up
	AGENTMESH_TEST_ENGINES=postgres env -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN scripts/db-reset.sh --no-preflight
	@mkdir -p $(TEST_OUT)
	TZ=Asia/Kolkata AGENTMESH_TEST_ENGINES=postgres AGENTMESH_API_ENGINE=postgres \
		scripts/with-keys.sh --scan $(TEST_OUT) AGENTMESH_TEST_PG_PW -- $(API_GOTEST)
	@$(API_SENTINEL)

api-test-oracle:
	$(MAKE) --no-print-directory preflight AGENTMESH_TEST_ENGINES=oracle
	AGENTMESH_TEST_ENGINES=oracle env -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN scripts/db-reset.sh --no-preflight
	@mkdir -p $(TEST_OUT)
	TZ=Asia/Kolkata AGENTMESH_TEST_ENGINES=oracle AGENTMESH_API_ENGINE=oracle \
		scripts/with-keys.sh --scan $(TEST_OUT) AGENTMESH_TEST_ADB_PW -- $(API_GOTEST)
	@$(API_SENTINEL)

selected: $(SELECTED)

selected-print:
	@$(if $(SELECTED),echo $(SELECTED),:)
