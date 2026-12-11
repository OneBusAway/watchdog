VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS := -ldflags="-X main.version=$(VERSION)"

.PHONY: compile docker fmt fmt-check sqlc sqlc-check test test-db vet promtool-test e2e e2e-up e2e-down e2e-logs

# sqlc is run through `go run` at a pinned version so every developer and CI
# generate identical code without a separate install. It needs cgo (the
# PostgreSQL parser is C), which the default Go toolchain provides.
SQLC_VERSION ?= v1.31.1
SQLC := go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)

# PR #186 reports running the panel suite with prom/prometheus locally; the
# cached image used for that run reports promtool 3.15.0.
PROMETHEUS_VERSION ?= v3.15.0
PROMTOOL := docker run --rm --volume "$(CURDIR):/work" --workdir /work --entrypoint=/bin/promtool prom/prometheus:$(PROMETHEUS_VERSION)
PROMETHEUS_TEST_FILES := $(wildcard prometheus/tests/*.yml)
PROMETHEUS_RULE_FILES := $(wildcard prometheus/rules/*.yml)

compile:
	CGO_ENABLED=0 go build -v $(LDFLAGS) -o . ./cmd/watchdog

docker:
	docker build --build-arg VERSION=$(VERSION) -t watchdog .

fmt:
	gofmt -w .

# Reports unformatted files instead of rewriting them. CI runs this target, so
# the check has one definition a developer can also run locally.
#
# gofmt writes parse errors to stderr and exits non-zero, so both streams and
# the exit status have to be checked: capturing stdout alone lets a .go file
# that gofmt cannot parse pass silently. That is not hypothetical for files
# under testdata/, which gofmt walks but go build and go vet do not.
fmt-check:
	@out=$$(gofmt -l . 2>&1); status=$$?; \
	if [ $$status -ne 0 ]; then \
		echo "gofmt failed (exit $$status):"; \
		echo "$$out"; \
		exit $$status; \
	fi; \
	if [ -n "$$out" ]; then \
		echo "The following files need 'make fmt':"; \
		echo "$$out"; \
		exit 1; \
	fi

test:
	go test ./...

# Runs the PostgreSQL tests in internal/db, internal/history and
# internal/investigation, which skip unless WATCHDOG_TEST_DATABASE_URL points at
# a database they may create schemas in.
# Each test migrates its own temporary schema and drops it afterwards.
test-db:
	@if [ -z "$$WATCHDOG_TEST_DATABASE_URL" ]; then \
		echo "Set WATCHDOG_TEST_DATABASE_URL, e.g. postgres://watchdog:watchdog@localhost:5432/watchdog?sslmode=disable"; \
		exit 1; \
	fi
	go test -count=1 ./internal/db/... ./internal/history/... ./internal/investigation/...

# Checks dashboard coverage, Prometheus rule syntax and the promtool test suite.
promtool-test:
	go test ./internal/grafana
	$(PROMTOOL) test rules $(PROMETHEUS_TEST_FILES)
	$(PROMTOOL) check rules $(PROMETHEUS_RULE_FILES)

# Regenerates internal/db/dbgen from internal/db/queries and the migrations.
sqlc:
	$(SQLC) generate

# Fails if internal/db/dbgen is out of date. CI runs this target.
sqlc-check:
	$(SQLC) diff

# The integration and e2e tests are behind build tags. The integration tests
# never run in CI, and the e2e tests run only in their own CI job, which
# starts the Docker stack. Without this, nothing else type-checks them in the
# jobs that build the code, and they rot silently. The tagged run is a
# superset of the untagged one for as long as no file carries a !integration or
# !e2e constraint -- add one and this stops covering it.
vet:
	go vet -tags=integration,e2e ./...

# End-to-end tests: Watchdog, PostgreSQL and the feedsim feed simulator in
# Docker. feedsim serves scenarios that inject incidents on demand, and the
# cases in test/e2e/cases check what the investigation API returns. See
# test/e2e/README.md.
E2E_COMPOSE = docker compose -f test/e2e/docker-compose.yml

# Takes down the stack from the last run first, so every run gets new
# containers and an empty database (PostgreSQL keeps its data on tmpfs).
# `up` alone keeps a running container whose image and configuration haven't
# changed, with the history and in-memory state of the runs before. The stack
# stays up afterwards, for running one case with go test and inspecting it.
e2e-up:
	$(E2E_COMPOSE) down --remove-orphans
	$(E2E_COMPOSE) up -d --build --wait

# Runs the suite between two downs: the first is the guard above, the second
# cleans up, so nothing keeps running once the suite is done. The containers'
# logs are saved to test/e2e/out/stack.log before the cleanup, since they go
# with the containers. Starting the stack, the tests, the logs and the cleanup
# share one shell, so a stack that never gets healthy or a failing suite is
# still logged and taken down, and make still exits with its status.
# The logs are written to stack.log.tmp and renamed to stack.log only once the
# capture succeeds, so a stack.log is always complete: when a run is stopped
# mid-capture there is none, and CI collects the logs from the stack instead.
# A capture or cleanup that fails makes the run fail, but a suite failure's
# status comes first.
# No package argument: in local directory mode go test shows the list of slow
# checks the suite prints, even when every case passes.
e2e:
	$(E2E_COMPOSE) down --remove-orphans
	@status=0; \
	rm -f test/e2e/out/stack.log test/e2e/out/stack.log.tmp; \
	$(E2E_COMPOSE) up -d --build --wait && (cd test/e2e && go test -tags=e2e -count=1) || status=$$?; \
	echo "Saving the containers' logs to test/e2e/out/stack.log"; \
	mkdir -p test/e2e/out; \
	if $(E2E_COMPOSE) logs --no-color --timestamps > test/e2e/out/stack.log.tmp 2>&1; then \
		mv test/e2e/out/stack.log.tmp test/e2e/out/stack.log; \
	else \
		echo "Could not save the containers' logs, see test/e2e/out/stack.log.tmp" >&2; \
		[ $$status -ne 0 ] || status=1; \
	fi; \
	$(E2E_COMPOSE) down --remove-orphans || { s=$$?; [ $$status -ne 0 ] || status=$$s; }; \
	exit $$status

e2e-logs:
	$(E2E_COMPOSE) logs -f watchdog feedsim

e2e-down:
	$(E2E_COMPOSE) down --remove-orphans
