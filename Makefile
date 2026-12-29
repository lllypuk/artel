.PHONY: preflight build lint test test-race test-e2e test-acp-e2e test-stats-e2e test-notifications-e2e test-callbacks-e2e test-block-reactions-e2e test-tui-e2e observer-build observer-check check

GOLANGCI_LINT ?= golangci-lint
export GOLANGCI_LINT
E2E_JOBS ?= 4
export E2E_JOBS

preflight:
	./scripts/preflight

build: preflight
	mkdir -p build/bin
	go build -o build/bin/arteld ./cmd/arteld
	go build -o build/bin/artelctl ./cmd/artelctl
	go build -o build/bin/arteltui ./cmd/arteltui
	go build -o build/bin/artel ./cmd/artel
	go build -o build/bin/artel-efficiency ./cmd/artel-efficiency

lint: preflight
	@test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; exit 1; }
	$(GOLANGCI_LINT) run ./...

test: preflight
	python3 -B -m unittest discover -s tests -p 'test_*.py'
	python3 -B scripts/run-go-tests ./...

test-race: preflight
	python3 -B scripts/run-go-tests --race --timeout 20m ./...

test-e2e: preflight observer-build
	./scripts/e2e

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

# Dependencies are installed explicitly in this private workspace with npm ci
# --ignore-scripts; never install tools or alter global Pi configuration here.
observer-build:
	./scripts/preflight --observer
	npm --prefix integrations/pi-observer run build

observer-check:
	./scripts/preflight --observer
	npm --prefix integrations/pi-observer run check
	go test ./internal/api -run '^TestObserverOpenAPI$$' -count=1

check:
	$(MAKE) lint
	$(MAKE) test
	$(MAKE) test-race
	$(MAKE) build
	$(MAKE) observer-check
	env -u ARTEL_TEST_BIN_DIR $(MAKE) -j$(E2E_JOBS) test-e2e test-acp-e2e test-stats-e2e test-notifications-e2e test-callbacks-e2e test-block-reactions-e2e test-tui-e2e
