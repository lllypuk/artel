.PHONY: preflight build lint test test-race test-acp-e2e test-stats-e2e test-notifications-e2e test-callbacks-e2e test-block-reactions-e2e test-tui-e2e check

GOLANGCI_LINT ?= golangci-lint
export GOLANGCI_LINT
E2E_JOBS ?=
export E2E_JOBS

preflight:
	./scripts/preflight

build: preflight
	mkdir -p build/bin
	go build -o build/bin/ ./cmd/arteld ./cmd/artelctl ./cmd/arteltui ./cmd/artel

lint: preflight
	@test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; exit 1; }
	$(GOLANGCI_LINT) run ./...

test: preflight
	python3 -B -m unittest discover -s tests -p 'test_*.py'
	python3 -B scripts/run-go-tests ./...

test-race: preflight
	python3 -B scripts/run-go-tests --race --timeout 20m ./...

test-acp-e2e: preflight
	./scripts/with-test-binaries python3 -B tests/e2e/acp_acceptance.py

test-stats-e2e: preflight
	./scripts/with-test-binaries python3 -B tests/e2e/stats_acceptance.py

test-notifications-e2e: preflight
	./scripts/with-test-binaries python3 -B tests/e2e/notifications_acceptance.py

test-callbacks-e2e: preflight
	./scripts/with-test-binaries python3 -B tests/e2e/callbacks_acceptance.py

test-block-reactions-e2e: preflight
	./scripts/with-test-binaries python3 -B tests/e2e/block_reactions_acceptance.py

test-tui-e2e: preflight
	./scripts/with-test-binaries python3 -B tests/e2e/tui_acceptance.py

check:
	python3 -B scripts/run-check
