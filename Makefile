.PHONY: build build-mcponly build-server build-deploy build-all vet fmt-check lint test test-linux test-server test-conformance test-race tidy-check generate generate-check check-gates deploy-e2e check-gates-selftest platform-check verify docker-image docker-smoke vet-cross release-check release-lint release-install-check vet-tags spec-lint cats-run cats-selftest pen-check pen-selftest windows-test windows-test-selftest verify-linux verify-linux-selftest hooks-check pre-push-selftest check-gates-signal-selftest pre-push-checks anchors-check check-gates-anchors-selftest
export CGO_ENABLED=0

# The packages that build and test on this host (every package on Linux; elsewhere those whose tests link no
# server-only code: ADR 0030 addendum of 2026-12-04). A failed or empty selection fails the target.
define NATIVE
pk="$$(go run ./tools/pkgsets native $(1))" && [ -n "$$pk" ] || { echo "$@: the package selection failed (go run ./tools/pkgsets native)"; exit 1; }
endef

build:       ## Build the agentmesh binary (no cgo), as the release build will
	go build -trimpath -o agentmesh .
build-mcponly: ## Build the agentmesh-mcponly binary (no cgo; the MCP-only client)
	go build -trimpath -o agentmesh-mcponly ./cmd/agentmesh-mcponly
build-all:   ## Compile the native packages, and every package for Linux
	@$(call NATIVE); go build $$pk
	GOOS=linux go build ./...
vet:         ## go vet over the native packages (vet-cross vets every package for Linux)
	@$(call NATIVE); go vet $$pk
fmt-check:   ## gofmt over this module's Go files (files, never directories: gofmt recurses into a directory argument)
	@out=$$(gofmt -l $$(go list -f '{{range .GoFiles}}{{$$.Dir}}/{{.}} {{end}}{{range .TestGoFiles}}{{$$.Dir}}/{{.}} {{end}}{{range .XTestGoFiles}}{{$$.Dir}}/{{.}} {{end}}' ./...)); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
lint:        ## golangci-lint v2 default linters over the native packages (vet-cross lints every package for Linux)
	@$(call NATIVE,-dirs); golangci-lint run $$pk
test:        ## Unit tests of the native packages, without internal/conformance (no Docker needed)
	@$(call NATIVE); go test $$(printf '%s\n' $$pk | grep -v '^github.com/ericfitz/agentmesh/internal/conformance')
test-linux:  ## CMD (default: make test test-conformance) on the working tree in a Linux container with a sibling Postgres (needs Docker)
	bash scripts/verify-linux.sh --tree $(if $(CMD),-- $(CMD))
test-server: ## Every test that runs on Linux only. On Linux: the conformance suites here (make test ran the rest). Elsewhere: make test-linux
	@if [ "$$(go env GOHOSTOS)" = linux ]; then $(MAKE) test-conformance; else $(MAKE) test-linux; fi
test-race:   ## Every package under the race detector, suites included (needs Postgres like verify)
	go test -race -count=1 ./...
tidy-check:  ## go.mod and go.sum are tidy (part of verify; also a step of the dispatch-only ci.yml)
	go mod tidy -diff
generate:    ## Regenerate internal/gen from api/openapi.yaml with the pinned oapi-codegen
	go tool oapi-codegen -config api/oapi-codegen.yaml api/openapi.yaml
	go tool oapi-codegen -config api/oapi-codegen-spec.yaml api/openapi.yaml
generate-check: generate  ## Fail when internal/gen is not exactly what api/ generates (modified, staged, deleted or untracked files after regeneration)
	@dirty=$$(git status --porcelain --untracked-files=all -- internal/gen); if [ -n "$$dirty" ]; then echo "internal/gen is stale or polluted (run make generate, then commit or remove):"; echo "$$dirty"; git --no-pager diff --stat -- internal/gen; exit 1; fi
VACUUM_MIN_VERSION := 0.36.2
VACUUM ?= vacuum

build-deploy: ## Build the agentmesh-deploy binary (no cgo; the local deployment tool and the root CA tool)
	go build -trimpath -o agentmesh-deploy ./cmd/agentmesh-deploy

build-server: ## Build the agentmesh-server binary for Linux (no cgo; it runs on Linux only and ships only in the container image)
	GOOS=linux go build -trimpath -o agentmesh-server ./cmd/agentmesh-server

spec-lint:   ## vacuum lint of api/openapi.yaml with api/vacuum-ruleset.yaml at fail-severity info (part of verify; needs vacuum $(VACUUM_MIN_VERSION) or newer)
	@command -v $(VACUUM) >/dev/null 2>&1 || { echo "spec-lint: vacuum is not installed; run: go install github.com/daveshanley/vacuum@v$(VACUUM_MIN_VERSION) (or brew install vacuum; $(VACUUM_MIN_VERSION) or newer)"; exit 1; }
	@v="$$($(VACUUM) version 2>/dev/null | tr -d '[:space:]' | sed 's/^v//')"; awk -v have="$$v" -v want="$(VACUUM_MIN_VERSION)" 'BEGIN { nh = split(have, h, "."); split(want, w, "."); if (nh < 3 || have !~ /^[0-9]+\.[0-9]+\.[0-9]+$$/) exit 1; for (i = 1; i <= 3; i++) { if (h[i] + 0 > w[i] + 0) exit 0; if (h[i] + 0 < w[i] + 0) exit 1 } exit 0 }' || { echo "spec-lint: vacuum $$v installed, want $(VACUUM_MIN_VERSION) or newer"; exit 1; }
	$(VACUUM) lint -r api/vacuum-ruleset.yaml -n info -d -q -b --no-clip api/openapi.yaml
test-conformance:  ## Store and Bus conformance suites on SQLite and Postgres; -count=1 so an unreachable Postgres can never be masked by the test cache
	go test -count=1 -p 1 -timeout 30m ./internal/conformance/...
	@# the bus suite runs through local.New and through the generated client over the in-process transport (spec 10, Milestone 4 exit)
	AGENTMESH_BUS_TRANSPORT=inproc go test -count=1 -p 1 -timeout 30m ./internal/conformance/bus/
check-gates:  ## Prove the negative halves: an unreachable Postgres fails the suites, unit tests exclude the suites, nothing skips, the generator reacts to the schema, the suites fail with no Docker and no variable (needs Docker for the busybox run). On a host that is not Linux the three steps that run server tests run in the Linux container
	@if [ "$$(go env GOHOSTOS)" = linux ]; then bash scripts/check-gates.sh; else rc=0; bash scripts/verify-linux.sh --tree -- bash scripts/check-gates.sh --server || rc=1; bash scripts/check-gates.sh --host || rc=1; exit $$rc; fi
check-gates-selftest:  ## Prove the gate scripts fire: one mutation per check in a throwaway worktree of COMMIT (default HEAD; minutes; a dispatch-only ci.yml job, not part of verify)
	bash scripts/check-gates-selftest.sh $(COMMIT)
deploy-e2e: ## agentmesh-deploy against real Docker: builds agentmesh-server:local, then TestDeployEndToEnd (part of verify; needs Docker and the pinned Postgres and Dex images)
	$(MAKE) docker-image
	go vet -tags deploye2e ./internal/deploy/
	go test -tags deploye2e -count=1 -timeout 20m -run '^TestDeployEndToEnd$$' -v ./internal/deploy/
docker-image: ## Build the agentmesh-server:local Docker image (not part of verify)
	docker build -t agentmesh-server:local .
docker-smoke: ## Build the image and smoke-test it with Docker (not part of verify; a dispatch-only ci.yml job)
	bash scripts/docker-smoke.sh
vet-cross:   ## go vet and golangci-lint of every package for Linux (amd64, arm64), and of the native packages for Windows; the client binaries compile for Windows and macOS (part of verify)
	GOOS=linux GOARCH=amd64 go vet ./...
	GOOS=linux GOARCH=arm64 go vet ./...
	GOOS=linux golangci-lint run ./...
	@$(call NATIVE,-goos windows); GOOS=windows GOARCH=amd64 go vet $$pk && GOOS=windows GOARCH=arm64 go vet $$pk
	@$(call NATIVE,-goos windows -dirs); GOOS=windows golangci-lint run $$pk
	for t in windows/amd64 windows/arm64 darwin/arm64; do GOOS=$${t%/*} GOARCH=$${t#*/} go build . ./cmd/agentmesh-mcponly ./cmd/agentmesh-deploy || exit 1; done
	$(MAKE) vet-tags
vet-tags:    ## go vet and go build for each external key provider build tag alone and all four together, on linux (the server runs on Linux only)
	bash scripts/vet-tags.sh
release-check: ## Not part of verify (a dispatch-only ci.yml job). Release tooling: check-pins, the installer, release, render and build-archive harnesses, the local dry run (test-pipeline). Needs bash, git, go, python3, jq, shasum, OpenSSL 3, ruby, tar, zip, curl; docker on macOS
	bash release/check-pins.sh
	bash release/test-install.sh --self-test
	bash release/test-release.sh
	bash release/test-render.sh
	bash release/build-archive.sh --self-test
	bash release/test-pipeline.sh
release-lint: ## actionlint over the workflows and shellcheck over release/, scripts/ and install.sh (not part of verify; a dispatch-only ci.yml job)
	@for t in actionlint shellcheck; do command -v $$t >/dev/null || { echo "release-lint: $$t is not installed"; exit 1; }; done
	actionlint .github/workflows/*.yml
	shellcheck -x release/*.sh scripts/*.sh scripts/lib/*.sh scripts/testdata/cats-fake/cats scripts/testdata/windows-test/vmrun scripts/testdata/windows-test/security scripts/testdata/verify-linux/docker .githooks/pre-commit .githooks/pre-push
	shellcheck -s sh install.sh
release-install-check: ## The installer matrix in Docker (RELEASE_INSTALL_ARGS=--quick for one image; not part of verify; a dispatch-only ci.yml job)
	bash release/test-install.sh $(RELEASE_INSTALL_ARGS)
verify:      ## Done gate (CLAUDE.md): the hooks path, build (the client, the MCP-only client, the server and the deploy tool), the m4, m5, m6, m7, m8 and m10 dependency rules, the m11 client import rule, platform-check, vet, gofmt, lint, spec lint, tidy go.mod, generated-code freshness, the mutation anchors, unit tests, conformance suites on both engines (on a host that is not Linux, the Linux-only tests run in a container: test-server), gate checks, the deploy tool's end-to-end test against real Docker (deploy-e2e), the enterprise number, cross-platform vet (vet-cross), the five harness selftests (pre-push, gates signal, gates anchors, verify-linux, windows-test)
	$(MAKE) hooks-check
	$(MAKE) build
	$(MAKE) build-all
	$(MAKE) build-mcponly
	$(MAKE) build-server
	$(MAKE) build-deploy
	bash scripts/m10-exit-checks.sh --deps-only
	bash scripts/m11-exit-checks.sh --deps-only
	bash scripts/m5-exit-checks.sh --deps-only
	bash scripts/m6-exit-checks.sh --deps-only
	bash scripts/m4-exit-checks.sh --deps-only
	bash scripts/m7-exit-checks.sh --deps-only
	bash scripts/m8-exit-checks.sh --deps-only
	$(MAKE) platform-check
	$(MAKE) vet
	$(MAKE) fmt-check
	$(MAKE) lint
	$(MAKE) spec-lint
	$(MAKE) tidy-check
	$(MAKE) generate-check
	$(MAKE) anchors-check
	$(MAKE) test
	$(MAKE) test-server
	$(MAKE) check-gates
	$(MAKE) deploy-e2e
	$(MAKE) pen-check
	$(MAKE) vet-cross
	$(MAKE) pre-push-selftest
	$(MAKE) check-gates-signal-selftest
	$(MAKE) check-gates-anchors-selftest
	$(MAKE) verify-linux-selftest
	$(MAKE) windows-test-selftest
	@echo "verify: OK"

cats-run:    ## One CATS campaign against a throwaway server (needs cats and Java; not part of verify)
	bash scripts/cats-harness.sh run
cats-selftest: ## The harness selftest with the fake cats (no Java; block 40 of check-gates-selftest runs it once unmutated and under mutation)
	bash scripts/cats-harness-selftest.sh
	bash scripts/cats-precommit-selftest.sh
platform-check: ## No package a client links has Windows or macOS tests that link server-only code (tools/pkgsets; ADR 0030 addendum 2026-12-04; part of verify)
	go run ./tools/pkgsets check
pen-check:   ## Refuse 0, the documentation number 32473 and a malformed enterprise number in internal/pki (ADR 0019, Decisions 47 and 50; part of verify)
	bash scripts/pen-gate.sh
pen-selftest: ## The pen-check gate against six generated files
	bash scripts/pen-gate-selftest.sh

COMMIT ?= HEAD
windows-test: ## The Windows checks of COMMIT (default HEAD) in the test VM through vmrun, unattended (docs/windows-test.md; not part of verify)
	bash scripts/windows-test.sh $(COMMIT)
windows-test-selftest: ## scripts/windows-test.sh against a fake vmrun and security (no VM, no Keychain; part of verify)
	bash scripts/windows-test-selftest.sh
verify-linux: ## make test and the conformance suites of COMMIT (default HEAD) in a linux/arm64 container with a sibling Postgres (not part of verify)
	bash scripts/verify-linux.sh $(COMMIT)
verify-linux-selftest: ## scripts/verify-linux.sh against a fake docker (part of verify)
	bash scripts/verify-linux-selftest.sh
hooks-check: ## Refuse a clone whose core.hooksPath is not .githooks (first step of verify; passes under GITHUB_ACTIONS=true)
	bash scripts/pre-push.sh --hooks-check
check-gates-signal-selftest: ## scripts/check-gates-selftest.sh stops on SIGTERM, SIGINT, SIGHUP and SIGALRM and kills its foreground child (seconds; part of verify; issue #72)
	bash scripts/check-gates-signal-selftest.sh
anchors-check: ## Every anchor a covered helper of scripts/check-gates-selftest.sh checks occurs exactly once (the header lists the uncovered blocks) in the working tree (seconds; part of verify; issue #87)
	bash scripts/check-gates-selftest.sh --anchors-only
check-gates-anchors-selftest: ## The anchor-only mode against a clone with broken anchors (part of verify)
	bash scripts/check-gates-anchors-selftest.sh

pre-push-selftest: ## scripts/pre-push.sh: the path-rule table, the hook on stdin and --run with fake runners (part of verify)
	bash scripts/pre-push-selftest.sh
TIP = HEAD
BASE =
pre-push-checks: ## Run and record every check a push of TIP (default HEAD) selects: windows-test, verify-linux, gates-selftest by changed path since BASE (default: the merge-base with origin/main); all of them run even after a failure. The pre-push hook only verifies these records (issue #57)
	bash scripts/pre-push.sh --run $(or $(TIP),HEAD) $(BASE)
