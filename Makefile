# Done gate: make check = lint, then only what the change can affect, on
# Postgres: tools/affected reads the changed files and names the steps, the
# test packages and the CATS operations (its rules are in its package comment;
# ADR 0007 as amended 2026-12-30). A change to SQL dialect code or the word
# rules also runs its store packages on Oracle. Everything, on both engines,
# belongs to make release-check (run at a part merge or before a release).
#
# generate-check runs first, alone: it rewrites the generated files the other
# steps compile. The other steps of one check run at the same time, each with its log under
# .local/test-out/check/, and the test suites run as shards (tools/shardtest),
# so the gate takes the time of its slowest shard. CATS and the Oracle run
# follow, alone: they take what they take.
#
# Two runs of the gate in one tree are not supported: they share bin/govulncheck,
# the files under .local/test-out/ and .local/generate-check/. Use a worktree per run.
SHELL := /bin/bash
TAGS := store,apitest
TEST_OUT := .local/test-out
TOOLS := github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen golang.org/x/vuln/cmd/govulncheck

# What the suites run when nothing narrows them. make check narrows each to
# the packages the change affects.
UNIT_PKGS ?= ./...
STORE_PKGS ?= ./internal/store/... ./internal/handlers/kit/... ./internal/handlers/identity/... ./tools/...
# API_PKGS narrows the run, for example
# make api-test API_PKGS=./internal/apitest/chat/...
API_PKGS ?= ./internal/apitest/... ./cmd/...

# Files changed on this branch, in the working tree, and untracked (renames are
# not detected: a moved file selects by both its old and its new path); override with CHANGED=...
# The paths are computed against CHECK_BASE (ADR 0005 Decision 22): origin/main
# by default. An unknown base never
# means "nothing changed": a base that does not resolve, shares no history with
# HEAD or is not a plain ref name stops the targets that use CHANGED, naming
# it (scripts/check-base.sh, which also fetches origin/<branch> first).
# CHECK_BASE is read unexpanded ($(value), as RUN is below) and handed to the
# script quoted, as data: it is never run, expanded or put in a git command here.
CHECK_BASE ?= origin/main
sq = '$(subst ','\'',$(1))'
ifneq ($(filter check selected-print,$(or $(MAKECMDGOALS),check)),)
ifeq ($(origin CHANGED),undefined)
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
endif
# The plan: one word per decision (step:, unit:, store:, api:, oracle:, catsop:).
# A failed plan never means "nothing to run".
PLAN := $(shell CHANGED=$(call sq,$(CHANGED)) go run ./tools/affected --store $(call sq,$(STORE_PKGS)) --api $(call sq,$(API_PKGS)) && echo PLAN-OK)
ifeq ($(filter PLAN-OK,$(PLAN)),)
$(error cannot plan the run: tools/affected failed; fix it or run the suites by name)
endif
endif
plan = $(patsubst $(1):%,%,$(filter $(1):%,$(PLAN)))
step = $(if $(filter step:$(1),$(PLAN)),$(2))
comma := ,
empty :=
space := $(empty) $(empty)

.PHONY: check lint generate generate-check unit vuln image dev-up dev-down dev-up-test preflight store-test api-test api-test-postgres api-test-oracle cats db-reset selected-print unit-linux release-check

# make check. Engines are pinned on each step, whatever the caller's
# environment says, so no Oracle key is loaded unless dialect code changed.
check:
	@echo "check: lint$(patsubst step:%, %,$(filter step:%,$(PLAN))); $(words $(call plan,unit)) unit, $(words $(call plan,store)) store and $(words $(call plan,api)) API packages; $(if $(call plan,catsop),$(words $(call plan,catsop)) CATS operations,every CATS operation if cats runs) (CHANGED from $(origin CHANGED))"
	@$(call step,generate-check,scripts/steps.sh $(TEST_OUT)/check "generate-check|generate-check")
	@scripts/steps.sh $(TEST_OUT)/check "lint|lint" \
		$(call step,unit,"unit|unit|UNIT_PKGS=$(call plan,unit)") \
		$(call step,vuln,"vuln|vuln") \
		$(call step,store-test,"store-test|store-test|AGENTMESH_TEST_ENGINES=postgres|STORE_PKGS=$(call plan,store)") \
		$(call step,api-test,"api-test|api-test|AGENTMESH_API_ENGINE=postgres|API_PKGS=$(call plan,api)") \
		$(call step,image,"image|image")
	@$(call step,cats,scripts/steps.sh $(TEST_OUT)/check "cats|cats|CATS_OPS=$(subst $(space),$(comma),$(strip $(call plan,catsop)))")
	@$(if $(call plan,oracle),scripts/steps.sh $(TEST_OUT)/check "store-test-oracle|store-test|AGENTMESH_TEST_ENGINES=oracle|STORE_PKGS=$(call plan,oracle)",echo "check: no change to SQL dialect code or word rules; the Oracle suites run in make release-check")

# What make check would run for the change (or for CHANGED=...).
selected-print:
	@echo $(filter-out PLAN-OK,$(PLAN))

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
	go run ./tools/shardtest --json $(TEST_OUT)/unit.json -- $(UNIT_PKGS)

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
export AGENTMESH_TEST_ENGINES ?= postgres,oracle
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
# On Postgres alone the suite runs as shards, many test processes at once,
# each with its own run (tools/shardtest). A run that includes Oracle is one
# package at a time, never split: the one ADB has a session budget (ADR 0009).
# A shard's timeout is the tool's 60 minutes: on the ADB the applier's and the
# delivery package take 20 to 30 minutes each; this is a hang bound, not a
# target (ADR 0007 Decision 2).
ONE_AT_A_TIME := --one-at-a-time
store-test: preflight
	@$(if $(strip $(STORE_KEYS)),:,echo "store-test: AGENTMESH_TEST_ENGINES selects no known engine" >&2; exit 1)
	env -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN scripts/db-reset.sh --no-preflight
	@mkdir -p $(STORE_OUT)
	TZ=Asia/Kolkata AGENTMESH_TEST_OUT='$(CURDIR)/$(STORE_OUT)' scripts/with-keys.sh --scan $(STORE_OUT) $(strip $(STORE_KEYS)) -- \
		go run ./tools/shardtest --json $(STORE_OUT)/store.json $(if $(filter oracle,$(STORE_ENGINES)),$(ONE_AT_A_TIME)) -- -tags=store $(STORE_PKGS)
	@scripts/sentinel-scan.sh store-test $(STORE_OUT)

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

# Shards on Postgres, one package at a time on the ADB, as store-test: there
# the delivery package alone takes about 30 minutes.
API_TEST = go run ./tools/shardtest --json $(API_OUT)/api.json $(1) -- -tags=apitest $(API_PKGS)

api-test-postgres: API_OUT := $(TEST_OUT)/postgres
api-test-postgres:
	scripts/dev-db.sh up
	AGENTMESH_TEST_ENGINES=postgres env -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN scripts/db-reset.sh --no-preflight
	@mkdir -p $(API_OUT)
	TZ=Asia/Kolkata AGENTMESH_TEST_OUT='$(CURDIR)/$(API_OUT)' AGENTMESH_TEST_ENGINES=postgres AGENTMESH_API_ENGINE=postgres \
		scripts/with-keys.sh --scan $(API_OUT) AGENTMESH_TEST_PG_PW -- $(call API_TEST,)
	@scripts/sentinel-scan.sh api-test $(API_OUT)

api-test-oracle: API_OUT := $(TEST_OUT)/oracle
api-test-oracle:
	$(MAKE) --no-print-directory preflight AGENTMESH_TEST_ENGINES=oracle
	AGENTMESH_TEST_ENGINES=oracle env -u DB_RESET_RUN -u DB_RESET_RUN_GIVEN scripts/db-reset.sh --no-preflight
	@mkdir -p $(API_OUT)
	TZ=Asia/Kolkata AGENTMESH_TEST_OUT='$(CURDIR)/$(API_OUT)' AGENTMESH_TEST_ENGINES=oracle AGENTMESH_API_ENGINE=oracle \
		scripts/with-keys.sh --scan $(API_OUT) AGENTMESH_TEST_ADB_PW -- $(call API_TEST,$(ONE_AT_A_TIME))
	@scripts/sentinel-scan.sh api-test $(API_OUT)

# CATS OpenAPI fuzzing (Task C.10): scripts/cats-gate.sh builds and starts the
# server on the local Postgres with a run-scoped schema and a generated
# bootstrap file, gets a token for its administrator, runs CATS 16.0.0 or newer
# over the operations of api/cats-operations.txt (and every other operation for
# its 501; with CATS_OPS=<ids>, only those operations), prints run, passed and failed counts with the failing test names,
# and removes the run, the server and its temporary directory. The full report is under .local/test-out/cats/ (mode 600,
# ignored). scripts/cats.sh alone fuzzes a server that is already running.
cats:
	scripts/cats-gate.sh
