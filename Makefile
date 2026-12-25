GO ?= go
# Keep paced measurements in one serial stage. Both selectors match complete test names.
PERF_TEST := TestStatisticsQueriesMeetLatencyTargetOnOneYearDataset|TestAgentIngestionLoad1000PerMinuteIntegration
PERF_PATTERN := ^($(PERF_TEST))$$
BASE ?= origin/develop

.PHONY: build test vet lint lint-repo lint-new-code ci run-center run-agent release test-install test-docker-staging test-staging-deploy test-install-systemd shellcheck typecheck test-timing python-tests

## build compiles every package.
build:
	$(GO) build ./...

## test runs the unit tests.
test:
	python3 scripts/geo-test-fixtures.py
	$(GO) test ./...

## vet reports suspicious constructs.
vet:
	$(GO) vet ./...

## lint runs the repository gate (lint-repo) and then the new-code gate against BASE.
lint:
	$(MAKE) lint-repo
	$(MAKE) lint-new-code BASE="$(BASE)"

## lint-repo runs the repository gate shared by make lint and CI.
# Go leaves //go:build integration files out of the default build, so the default
# pass and the integration pass are separate runs with the same .golangci.yml.
# The fixture checks then prove both passes and the documented policy.
lint-repo:
	golangci-lint run
	golangci-lint run --build-tags integration
	python3 scripts/test_integration_lint.py

## lint-new-code checks complexity and auth security findings on changed lines against BASE.
lint-new-code:
	@if ! git rev-parse --verify --quiet "$(BASE)^{commit}" >/dev/null; then \
		printf 'error: BASE ref "%s" cannot be resolved\n' "$(BASE)" >&2; \
		exit 1; \
	fi
	@if ! git merge-base HEAD "$(BASE)" >/dev/null 2>&1; then \
		printf 'error: BASE ref "%s" has no merge base with HEAD\n' "$(BASE)" >&2; \
		exit 1; \
	fi
	golangci-lint run --config .golangci-new-code.yml --new-from-merge-base "$(BASE)"
	golangci-lint run --enable-only=gosec --new-from-merge-base "$(BASE)" ./internal/center/auth

## ci runs the same checks as CI: vet, test, build and lint.
ci: vet test build lint test-install test-docker-staging test-staging-deploy test-matrix typecheck python-tests

## run-center starts the command center from the current .env.
run-center:
	$(GO) run ./cmd/center

## run-agent starts a node agent from the current .env.
run-agent:
	$(GO) run ./cmd/agent run

.PHONY: migrate migrate-down

## migrate applies all pending embedded migrations using .env.
migrate:
	$(GO) run ./internal/center/db/cmd/migrate up

## migrate-down rolls back the latest migration (destructive; verify DB first).
migrate-down:
	$(GO) run ./internal/center/db/cmd/migrate down

.PHONY: test-integration
## test-integration runs the functional database tests with race detection.
test-integration:
	python3 scripts/geo-test-fixtures.py
	python3 scripts/integration-report.py $(GO) test -race -p 1 -tags integration -count=1 -skip '$(PERF_PATTERN)' ./...

.PHONY: test-perf-latency
## test-perf-latency measures statistics queries and ingestion, one package at a time.
test-perf-latency:
	python3 scripts/geo-test-fixtures.py
	$(GO) test -race -p 1 -tags integration -count=1 -v -run '$(PERF_PATTERN)' ./internal/center/stats ./internal/center/server

## shellcheck lints the shell scripts shipped or used by the project.
shellcheck:
	shellcheck internal/center/install/install.sh scripts/verify-final.sh scripts/test-install.sh tests/install-systemd/run.sh tests/install-systemd/in-container.sh internal/center/installer/*_remote.sh deploy/prod/prod.sh deploy/prod/entrypoint.sh deploy/observability/observe.sh deploy/observability/probe.sh deploy/docker/entrypoint.sh deploy/docker/node-entrypoint.sh deploy/docker/nodes.sh scripts/test-docker-staging.sh deploy/docker/stg-deploy.sh scripts/test-staging-deploy.sh

## test-install runs ShellCheck and the installer test against a fake download server.
test-install: shellcheck
	sh scripts/test-install.sh

## test-docker-staging checks the staging interval defaults with fake psql, curl, docker and speedtest binaries.
test-docker-staging:
	bash scripts/test-docker-staging.sh deploy/docker/stg-deploy.sh scripts/test-staging-deploy.sh

## test-staging-deploy checks the staging deploy script with fake docker, curl, node and cloudflared.
test-staging-deploy:
	bash scripts/test-staging-deploy.sh

## test-install-systemd runs the installer and uninstall path under real systemd in Docker.
test-install-systemd:
	bash tests/install-systemd/run.sh

## typecheck validates the UI JavaScript with JSDoc types and emits no build output.
typecheck:
	npm run typecheck

## python-tests runs the tooling and observability suites without Docker.
python-tests:
	python3 -m unittest discover -s tests/lib
	python3 -m unittest discover -s tests/observability

## test-timing runs the unit suite and checks each package against its timing budget.
test-timing:
	python3 scripts/test-timing.py

VERSION ?= $(shell git describe --tags --exact-match 2>/dev/null | sed 's/^v//' || true)
ifeq ($(strip $(VERSION)),)
VERSION := 0.0.0-dev+$(shell git rev-parse --short HEAD)
endif
COMMIT := $(shell git rev-parse HEAD)
BUILT_AT := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
DIST ?= dist
LDFLAGS = -s -w -X main.version=$(VERSION)

## release builds static binaries and SHA256SUMS into $(DIST): agent for linux amd64 and arm64,
## center and migrate for linux amd64, plus the agent service unit. Set VERSION=x.y.z to stamp them.
release:
	rm -rf $(DIST)
	mkdir -p $(DIST)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST)/speedtest-agent-linux-amd64 ./cmd/agent
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST)/speedtest-agent-linux-arm64 ./cmd/agent
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST)/speedtest-center-linux-amd64 ./cmd/center
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST)/speedtest-migrate-linux-amd64 ./internal/center/db/cmd/migrate
	cp deploy/speedtest-agent.service $(DIST)/speedtest-agent.service
	cd $(DIST) && sha256sum speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-center-linux-amd64 speedtest-migrate-linux-amd64 speedtest-agent.service > SHA256SUMS
	python3 scripts/release-manifest.py "$(DIST)" "$(VERSION)" "$(COMMIT)" "$(BUILT_AT)"
	@echo "release $(VERSION) written to $(DIST)/"


## release-public: public profile (-tags speedtest_public) into a NEW caller-chosen PUBLIC_DIST. Never deletes or
## overwrites anything: no rm, no mkdir -p on the root, noclobber redirects, no-clobber renames verified afterwards.
## PUBLIC_DIST must not exist (not even as a dangling symlink) and its parent must be an existing directory; the root
## is claimed with a single plain mkdir on the canonical path (realpath -e of the parent + basename), so a pre-existing
## dir or symlink at the target makes the claim fail. Never touches $(DIST), never runs release-manifest.py.
## Served payload root: $(PUBLIC_DIST)/payload/{speedtest-agent-linux-amd64,speedtest-agent-linux-arm64,
## speedtest-agent.service,SHA256SUMS}. Not served: $(PUBLIC_DIST)/bin/{speedtest-center-linux-amd64,
## speedtest-migrate-linux-amd64}. center's install.manifestPin = lowercase hex sha256 of payload/SHA256SUMS.
## Fail-closed: $(PUBLIC_DIST)/INCOMPLETE exists until the very end; center is built as bin/*.partial and only renamed
## to speedtest-center-linux-amd64 after everything else succeeded, then INCOMPLETE is renamed to COMPLETE. Any
## failure leaves the output unapproved. Use the directory only if COMPLETE exists and INCOMPLETE is absent.
## Pick a new PUBLIC_DIST after a failed build. Offline: GOPROXY=off, GOTOOLCHAIN=local.
## Requires GNU coreutils (realpath -e/-m, mv -T). Example: make release-public PUBLIC_DIST=out/public-x.y.z VERSION=x.y.z
export PUBLIC_DIST
PUBLIC_GO = CGO_ENABLED=0 GOOS=linux GOPROXY=off GOTOOLCHAIN=local $(GO) build -trimpath -tags speedtest_public
PUBLIC_PIN_VAR = github.com/jooservices/speedtest/internal/center/install.manifestPin
release-public:
	@set -euC; LC_ALL=C; export LC_ALL; \
	fail() { echo "release-public: $$*" >&2; exit 1; }; \
	p=$${PUBLIC_DIST-}; \
	case $$p in '') fail "set PUBLIC_DIST=<new dir under an existing parent>";; -*) fail "PUBLIC_DIST must not start with -";; esac; \
	base=$$(basename -- "$$p"); par=$$(dirname -- "$$p"); \
	case $$base in ''|.|..|/) fail "PUBLIC_DIST must name a new directory, not '$$base'";; esac; \
	if [ -e "$$p" ] || [ -L "$$p" ]; then fail "PUBLIC_DIST already exists (refusing to reuse or follow it): $$p"; fi; \
	pr=$$(realpath -e -- "$$par") || fail "parent of PUBLIC_DIST does not exist: $$par"; \
	[ -d "$$pr" ] || fail "parent of PUBLIC_DIST is not a directory: $$pr"; \
	r=$${pr%/}/$$base; \
	if [ -e "$$r" ] || [ -L "$$r" ]; then fail "PUBLIC_DIST already exists: $$r"; fi; \
	d=$$(realpath -m -- '$(DIST)'); [ -n "$$d" ] || fail "DIST is empty"; \
	case "$$r/" in "$$d/"*) fail "PUBLIC_DIST overlaps DIST";; esac; \
	case "$$d/" in "$$r/"*) fail "PUBLIC_DIST overlaps DIST";; esac; \
	case "$$(pwd -P)/" in "$$r/"*) fail "PUBLIC_DIST is cwd or an ancestor";; esac; \
	mkdir -m 0755 -- "$$r" || fail "could not claim $$r (exists or parent not writable)"; \
	if [ ! -d "$$r" ] || [ -L "$$r" ]; then fail "claimed path is not a plain directory: $$r"; fi; \
	: > "$$r/INCOMPLETE"; \
	mkdir -- "$$r/payload" "$$r/bin"; \
	echo "release-public: claimed $$r"; \
	GOARCH=amd64 $(PUBLIC_GO) -ldflags "$(LDFLAGS)" -o "$$r/payload/speedtest-agent-linux-amd64" ./cmd/agent; \
	GOARCH=arm64 $(PUBLIC_GO) -ldflags "$(LDFLAGS)" -o "$$r/payload/speedtest-agent-linux-arm64" ./cmd/agent; \
	cat -- deploy/speedtest-agent.service > "$$r/payload/speedtest-agent.service"; \
	( cd -- "$$r/payload" && sha256sum -- speedtest-agent-linux-amd64 speedtest-agent-linux-arm64 speedtest-agent.service > SHA256SUMS ); \
	pin=$$(sha256sum < "$$r/payload/SHA256SUMS"); pin=$${pin%% *}; \
	case $$pin in ''|*[!0-9a-f]*) fail "manifest pin is not lowercase hex: '$$pin'";; esac; \
	[ $${#pin} -eq 64 ] || fail "manifest pin is not 64 hex chars: '$$pin'"; \
	GOARCH=amd64 $(PUBLIC_GO) -ldflags "$(LDFLAGS)" -o "$$r/bin/speedtest-migrate-linux-amd64" ./internal/center/db/cmd/migrate; \
	GOARCH=amd64 $(PUBLIC_GO) -ldflags "$(LDFLAGS) -X $(PUBLIC_PIN_VAR)=$$pin" -o "$$r/bin/speedtest-center-linux-amd64.partial" ./cmd/center; \
	mv -n -T -- "$$r/bin/speedtest-center-linux-amd64.partial" "$$r/bin/speedtest-center-linux-amd64"; \
	if [ -e "$$r/bin/speedtest-center-linux-amd64.partial" ] || [ ! -f "$$r/bin/speedtest-center-linux-amd64" ]; then fail "center rename failed"; fi; \
	mv -n -T -- "$$r/INCOMPLETE" "$$r/COMPLETE"; \
	if [ -e "$$r/INCOMPLETE" ] || [ ! -f "$$r/COMPLETE" ]; then fail "completion marker rename failed"; fi; \
	echo "public release $(VERSION) written to $$r/ (serve only $$r/payload/, pin $$pin)"
.PHONY: release-public

.PHONY: test-ui lint-ui

## test-ui checks the contract-backed UI data layer without a database.
test-ui:
	npm test
	npm run test:coverage

## lint-ui checks syntax of the changed browser scripts.
lint-ui:
	npm run lint

.PHONY: e2e
## e2e runs the browser end-to-end scenarios against a real center and real agents (needs .env, psql and a Chromium).
e2e:
	node tests/e2e/main.mjs

.PHONY: test-matrix
## test-matrix fails when an operation of docs/openapi.yaml has no test or docs/test-matrix.md is stale.
test-matrix:
	node scripts/test-matrix.mjs

.PHONY: mutation-check
## mutation-check applies five deliberate breakages and requires the suite to catch each (needs .env).
mutation-check:
	python3 scripts/mutation-check.py

.PHONY: ui-coverage
## ui-coverage runs every browser and unit run that records UI coverage, then fails when a ui/assets/js file is under 85% of lines.
ui-coverage:
	node tests/e2e/main.mjs
	UI_TEST_PORT=$${E2E_HTTP_PORT:-0} node tests/ui/smoke.mjs
	UI_TEST_PORT=$${E2E_HTTP_PORT:-0} node tests/ui/wizard.mjs
	node tests/ui/coverage.mjs
	node scripts/ui-coverage.mjs --min 85

.PHONY: test-observability
## test-observability runs the Vector configuration tests in Docker. Use python-tests for dashboard and alert checks.
test-observability:
	docker run --rm -e OPENOBSERVE_URL=http://127.0.0.1:5080 -e OPENOBSERVE_USER=u -e OPENOBSERVE_PASSWORD=p -v "$(PWD)/deploy/observability/vector.yaml":/etc/vector/vector.yaml:ro timberio/vector:0.43.1-alpine test /etc/vector/vector.yaml
