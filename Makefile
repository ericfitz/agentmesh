# Done gate: make check = lint, generate-check, unit, vuln, then the change-selected
# suites (see the selection map) on Postgres only. A change to SQL dialect
# code or the word rules (DIALECT_PATHS) also runs the store suite on Oracle. The full Oracle store
# suite, the catalog parity check and the full CATS run belong to make
# release-check (run at a part merge or before a release).
#
# Two runs of the gate in one tree are not supported: they share bin/govulncheck,
# .local/test-out/unit.json and .local/generate-check/. Use a worktree per run.
SHELL := /bin/bash
TAGS := store,apitest
TEST_OUT := .local/test-out
TOOLS := github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen golang.org/x/vuln/cmd/govulncheck gotest.tools/gotestsum

# Files changed on this branch, in the working tree, and untracked (renames are
# not detected: a moved file selects by both its old and its new path); override with CHANGED=...
# The paths are computed against CHECK_BASE (ADR 0005 Decision 22): origin/main
# by default, origin/part-2 for a task PR into part-2. An unknown base never
# means "nothing changed": a base that does not resolve, shares no history with
# HEAD or is not a plain ref name stops the targets that use CHANGED, naming
# it (scripts/check-base.sh, which also fetches origin/<branch> first).
# CHECK_BASE is read unexpanded ($(value), as RUN is below) and handed to the
# script quoted, as data: it is never run, expanded or put in a git command here.
CHECK_BASE ?= origin/main
sq = '$(subst ','\'',$(1))'
ifeq ($(origin CHANGED),undefined)
ifneq ($(filter check selected selected-print selected-print-oracle,$(or $(MAKECMDGOALS),check)),)
CHECK_BASE_OUT := $(shell scripts/check-base.sh $(call sq,$(value CHECK_BASE)))
ifneq ($(firstword $(CHECK_BASE_OUT)),OK)
$(error $(wordlist 2,$(words $(CHECK_BASE_OUT)),$(CHECK_BASE_OUT)))
endif
MERGE_BASE := $(word 2,$(CHECK_BASE_OUT))
CHANGED_RAW := $(shell { git diff --no-renames --name-only $(MERGE_BASE) && git diff --no-renames --name-only HEAD && git ls-files --others --exclude-standard; } 2>/dev/null && echo CHANGED-OK)
ifeq ($(filter CHANGED-OK,$(CHANGED_RAW)),)
$(error cannot compute CHANGED: git diff or git ls-files failed; pass CHANGED=... or fix the repository)
endif
CHANGED := $(sort $(filter-out CHANGED-OK,$(CHANGED_RAW)))
# Handed to the sub-makes of this run, so they do not compute it again.
export CHANGED
endif
endif

# Selection map (the reset design's test-selection table as ADR 0004 Decision 5
# amended it): one pattern list per row; the rows are the table's, plus the two
# rows that decision added (a store path also selects api-test; db-reset.sh,
# with-keys.sh and this Makefile also select store-test). A path may sit in
# several rows.
# Docs row: these paths run nothing beyond lint.
DOCS_PATHS := docs/% %.md LICENSE .gitignore
CODE_CHANGED := $(filter-out $(DOCS_PATHS),$(CHANGED))

# Store rows (the part 2 inventory's section 6.5): one line per area, each
# stream editing only its own. A change only under an area's paths runs that
# area's target (store-test with the area's STORE_PKGS: the packages of the
# area and the store packages that import them; the PR that adds an importer
# adds the package to the importing area's directories below). Any other
# internal/store/ path runs the whole suite: the shared pieces (store.go, the
# seams, ports, hook, storetest, fixture, idrow) and, whatever the base, the
# schema, dialect, ora, pg and applier directories. The API row below also
# selects every internal/store/ path (ADR 0004 Decision 5), so a store change
# runs api-test too.
STORE_AREAS := identity chat delivery idempotency
STORE_DIRS_identity := internal/store/identities internal/store/tokens internal/store/bootstrap internal/handlers/kit internal/handlers/identity internal/bootstrapfile
STORE_DIRS_chat := internal/store/channels internal/store/messages internal/store/tasks internal/store/memories internal/store/search
STORE_DIRS_delivery := internal/store/delivery
STORE_DIRS_idempotency := internal/store/idempotency
STORE_AREA_PATHS := $(foreach a,$(STORE_AREAS),$(addsuffix /%,$(STORE_DIRS_$(a))))
STORE_PATHS := internal/store/% internal/handlers/kit/% internal/handlers/identity/% internal/bootstrapfile/% internal/access/% internal/secret/% internal/credential/% internal/cursor/% internal/name/% tools/dbreset/% tools/adbsetup/% tools/pgscram/% deploy/compose.yaml scripts/dev-db.sh scripts/lib/pg-target.sh scripts/test-preflight.sh scripts/db-reset.sh scripts/with-keys.sh Makefile go.mod go.sum
STORE_CHANGED := $(filter $(STORE_PATHS),$(CODE_CHANGED))
STORE_AREA_SUITES := $(foreach a,$(STORE_AREAS),$(if $(filter $(addsuffix /%,$(STORE_DIRS_$(a))),$(STORE_CHANGED)),store-test-$(a)))
STORE_SUITE := $(if $(STORE_CHANGED),$(if $(filter-out $(STORE_AREA_PATHS),$(STORE_CHANGED)),store-test,$(STORE_AREA_SUITES)))

# API row: the HTTP chain and its packages run api-test (Postgres unless
# AGENTMESH_API_ENGINE says otherwise), then cats (scripts/cats-gate.sh: the
# server binary on the local Postgres, Postgres only, so it is never in
# ORACLE_SELECTED). SELECTED is sorted, which puts cats after api-test.
API_PATHS := api/% scripts/cats% scripts/api-test-dispatch.sh internal/store/% internal/api/% internal/middleware/% internal/httpserver/% internal/problem/% internal/opmeta/% internal/ratelimit/% internal/handlers/% internal/oauth/% internal/wire/% internal/bootstrapfile/% internal/access/% internal/secret/% internal/credential/% internal/cursor/% internal/name/% internal/config/% internal/apitest/% cmd/% go.mod go.sum
API_CHANGED := $(filter $(API_PATHS),$(CODE_CHANGED))

# Scripts row (no suite of its own: lint covers them) and image row.
SCRIPTS_PATHS := scripts/%
IMAGE_PATHS := deploy/Dockerfile .dockerignore

# SQL dialect code: a change here also runs the store suite on Oracle (the
# shared dialect seam, both engines' modules, the schema files and the word
# rules of search, which both engines store and match).
DIALECT_PATHS := internal/store/ora/% internal/store/pg/% internal/store/dialect% internal/store/schema/% internal/words/%

# Last row: any other %.go, or any path no row names, selects everything.
UNNAMED_CHANGED := $(filter-out $(STORE_PATHS) $(API_PATHS) $(SCRIPTS_PATHS) $(IMAGE_PATHS),$(CODE_CHANGED))

SELECTED_ALL := $(sort \
	$(STORE_SUITE) \
	$(if $(API_CHANGED),api-test cats) \
	$(if $(filter $(IMAGE_PATHS),$(CODE_CHANGED)),image) \
	$(if $(UNNAMED_CHANGED),store-test api-test cats) \
)
# store-test covers every area target: never both.
SELECTED := $(if $(filter store-test,$(SELECTED_ALL)),$(filter-out $(addprefix store-test-,$(STORE_AREAS)),$(SELECTED_ALL)),$(SELECTED_ALL))

.PHONY: check lint generate generate-check unit vuln image dev-up dev-down dev-up-test preflight store-test $(addprefix store-test-,$(STORE_AREAS)) api-test api-test-postgres api-test-oracle cats db-reset selected selected-print selected-print-oracle unit-linux release-check

# The one Oracle run of the gate: the full store suite, when a path of DIALECT_PATHS changed.
ORACLE_SELECTED := $(if $(filter $(DIALECT_PATHS),$(CODE_CHANGED)),store-test)

# make check. Engines are pinned on the selected run, whatever the caller's
# environment says, so no Oracle key is loaded and the API suite runs on Postgres.
check: lint generate-check unit vuln
	@$(MAKE) --no-print-directory selected AGENTMESH_TEST_ENGINES=postgres AGENTMESH_API_ENGINE=postgres
	@$(if $(ORACLE_SELECTED),$(MAKE) --no-print-directory store-test AGENTMESH_TEST_ENGINES=oracle,echo "check: no change to SQL dialect code or word rules; the Oracle suites run in make release-check")

lint:
	scripts/check-tools.sh make golangci-lint vacuum shellcheck
	golangci-lint run --build-tags $(TAGS) ./...
	vacuum lint -r api/vacuum-ruleset.yaml -n info api/openapi.yaml
	shellcheck scripts/*.sh scripts/lib/*.sh
	scripts/public-scan.sh

generate:
	go generate ./internal/api/...

# Regenerates and compares with the working file, committed or not, then puts
# the working file back, so the check changes nothing (scripts/generate-check.sh).
generate-check:
	scripts/generate-check.sh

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

# The unit tests once more in a Linux container of the pinned Go image.
unit-linux:
	scripts/unit-linux.sh

# The kitchen-sink run, before a release: every suite, the store and API
# suites on both engines, a Linux pass, the image and the compose smoke test.
# Logs go to $(TEST_OUT)/release-check/; only a summary prints.
release-check:
	scripts/release-check.sh

# The server image for release-check, under the tag dev-up uses in this
# checkout: agentmesh-server:dev, or :<project> in a worktree
# (deploy/Dockerfile; the context excludes .local/ and .git/ through
# .dockerignore).
# Docker is reached through the same endpoint pinning as the scripts: a local
# unix socket only, never a remote DOCKER_HOST or context.
image:
	. scripts/docker-endpoint.sh && pin_docker_endpoint && . scripts/lib/pg-target.sh && resolve_pg_target . && \
		docker build -f deploy/Dockerfile -t "agentmesh-server:$$pg_image_tag" .

# The local stack (compose project agentmesh-dev in the main checkout, or
# agentmesh-wt-<hash> in a linked worktree): the server with TLS at
# https://localhost:8421. dev-down keeps the database volume; run
# scripts/dev-down.sh --purge to remove it (and before removing a worktree),
# or scripts/dev-down.sh --prune to remove orphaned worktree containers and
# volumes. dev-up passes nothing to scripts/dev-up.sh; run it directly for
# --take-over.
dev-up:
	scripts/dev-up.sh

dev-down:
	scripts/dev-down.sh

# The smoke test of the real local stack (builds, starts and cycles it, then
# leaves it up). release-check calls it.
dev-up-test:
	bash scripts/dev-up-smoke.sh

# The store suite on the engines AGENTMESH_TEST_ENGINES selects (default both).
# Only the selected engines' keys are loaded. The run fails if any file under
# $(TEST_OUT) holds a loaded key's value or the test sentinel password.
STORE_PKGS ?= ./internal/store/... ./internal/handlers/kit/... ./internal/handlers/identity/... ./tools/...
export AGENTMESH_TEST_ENGINES ?= postgres,oracle
comma := ,
empty :=
space := $(empty) $(empty)
STORE_ENGINES := $(subst $(comma), ,$(AGENTMESH_TEST_ENGINES))
# Each engine selection writes under its own directory (postgres, oracle or
# postgres-oracle), so a Postgres run and an Oracle run in one tree share no
# output file and each key scan reads only its own. Only the known names reach
# the path.
STORE_OUT = $(TEST_OUT)/$(subst $(space),-,$(strip $(if $(filter postgres,$(STORE_ENGINES)),postgres) $(if $(filter oracle,$(STORE_ENGINES)),oracle)))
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
# -timeout 60m: on the ADB the applier's and the delivery package take 20 to 30
# minutes each, and longer beside a second suite (ADR 0009); this is a hang
# bound, not a target (ADR 0007 Decision 2).
store-test: preflight
	@$(if $(strip $(STORE_KEYS)),:,echo "store-test: AGENTMESH_TEST_ENGINES selects no known engine" >&2; exit 1)
	env -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN scripts/db-reset.sh --no-preflight
	@mkdir -p $(STORE_OUT)
	TZ=Asia/Kolkata AGENTMESH_TEST_OUT='$(CURDIR)/$(STORE_OUT)' scripts/with-keys.sh --scan $(STORE_OUT) $(strip $(STORE_KEYS)) -- \
		go tool -modfile=tools.mod gotestsum --format pkgname-and-test-fails --jsonfile $(STORE_OUT)/store.json -- \
		-tags store -count=1 -p 1 -timeout 60m $(STORE_PKGS)
	@scripts/sentinel-scan.sh store-test $(STORE_OUT)

# store-test with one area's packages alone: the same recipe, so its sweep,
# preflight, --scan and sentinel check are not written twice. Only the area's
# directories that exist are named (go test fails on a pattern with no
# directory); an area with none yet fails here, naming itself.
STORE_AREA_TARGETS := $(addprefix store-test-,$(STORE_AREAS))
$(STORE_AREA_TARGETS): store-test-%:
	@pkgs='$(patsubst %,./%/...,$(wildcard $(STORE_DIRS_$*)))'; \
	if [ -z "$$pkgs" ]; then echo "store-test-$*: no package of the $* area exists yet" >&2; exit 1; fi; \
	$(MAKE) --no-print-directory store-test STORE_PKGS="$$pkgs"

# The API integration suite on one engine, AGENTMESH_API_ENGINE (default
# postgres). The selector is taken unexpanded ($(value), as RUN is above),
# checked in the shell as quoted data before anything runs, and only then
# mapped to one of two fixed targets, whose engine and key are literal. Only
# that engine is selected for storetest, so only its key is loaded; the stale
# sweep, TZ and the sentinel check are store-test's. The suite runs ./cmd/...
# too.
# An absent selector means postgres; one given empty is refused like any
# other value that is not an engine.
override API_ENGINE_GIVEN := $(value AGENTMESH_API_ENGINE)
override API_ENGINE_SET := $(if $(filter undefined,$(origin AGENTMESH_API_ENGINE)),,1)
unexport AGENTMESH_API_ENGINE
export API_ENGINE_GIVEN API_ENGINE_SET
api-test:
	@MAKE='$(MAKE)' scripts/api-test-dispatch.sh

# API_PKGS narrows the run, for a task's own package before its PR, for example
# make api-test API_PKGS=./internal/apitest/chat/...
# -timeout 60m: on the ADB the delivery package alone takes about 30 minutes
# (TestWatch_FanOutUnderLoad is about 8 of them); this is a hang bound, not a
# target (ADR 0007 Decision 2).
API_PKGS ?= ./internal/apitest/... ./cmd/...
API_GOTEST = go tool -modfile=tools.mod gotestsum --format pkgname-and-test-fails --jsonfile $(API_OUT)/api.json -- \
	-tags apitest -count=1 -p 1 -timeout 60m $(API_PKGS)

api-test-postgres: API_OUT := $(TEST_OUT)/postgres
api-test-postgres:
	scripts/dev-db.sh up
	AGENTMESH_TEST_ENGINES=postgres env -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN scripts/db-reset.sh --no-preflight
	@mkdir -p $(API_OUT)
	TZ=Asia/Kolkata AGENTMESH_TEST_OUT='$(CURDIR)/$(API_OUT)' AGENTMESH_TEST_ENGINES=postgres AGENTMESH_API_ENGINE=postgres \
		scripts/with-keys.sh --scan $(API_OUT) AGENTMESH_TEST_PG_PW -- $(API_GOTEST)
	@scripts/sentinel-scan.sh api-test $(API_OUT)

api-test-oracle: API_OUT := $(TEST_OUT)/oracle
api-test-oracle:
	$(MAKE) --no-print-directory preflight AGENTMESH_TEST_ENGINES=oracle
	AGENTMESH_TEST_ENGINES=oracle env -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN scripts/db-reset.sh --no-preflight
	@mkdir -p $(API_OUT)
	TZ=Asia/Kolkata AGENTMESH_TEST_OUT='$(CURDIR)/$(API_OUT)' AGENTMESH_TEST_ENGINES=oracle AGENTMESH_API_ENGINE=oracle \
		scripts/with-keys.sh --scan $(API_OUT) AGENTMESH_TEST_ADB_PW -- $(API_GOTEST)
	@scripts/sentinel-scan.sh api-test $(API_OUT)

# CATS OpenAPI fuzzing (Task C.10): scripts/cats-gate.sh builds and starts the
# server on the local Postgres with a run-scoped schema and a generated
# bootstrap file, gets a token for its administrator, runs CATS 16.0.0 or newer
# over the operations of api/cats-operations.txt (and every other operation for
# its 501), prints run, passed and failed counts with the failing test names,
# and removes the run, the server and its temporary directory. The full report is under .local/test-out/cats/ (mode 600,
# ignored). scripts/cats.sh alone fuzzes a server that is already running.
cats:
	scripts/cats-gate.sh

selected: $(SELECTED)

selected-print:
	@$(if $(SELECTED),echo $(SELECTED),:)

selected-print-oracle:
	@$(if $(ORACLE_SELECTED),echo $(ORACLE_SELECTED),:)
