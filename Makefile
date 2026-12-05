build: generate test server client

generate: sqlc
	go generate ./...

sqlc:
	go tool sqlc compile
	go tool sqlc generate

test:
	go test -v ./...

# Test database management
test-db-start:
	./scripts/test-db.sh start

test-db-stop:
	./scripts/test-db.sh stop

test-db-restart:
	./scripts/test-db.sh restart

test-db-status:
	./scripts/test-db.sh status

test-db-shell:
	./scripts/test-db.sh shell

test-db-reset:
	@echo "Resetting test database (drop, recreate, load schema)..."
	./scripts/test-db.sh reset

# Run unit tests only (fast, no dependencies)
test-unit:
	go test ./... -short -v

# Run integration tests (requires test database). -count=1: the results
# depend on the database, which the test cache doesn't see.
test-integration:
	@if [ -z "$$TEST_DATABASE_URL" ]; then \
		echo "Starting test database..." && \
		./scripts/test-db.sh start >/dev/null && \
		echo "Running integration tests..." && \
		TEST_DATABASE_URL="postgres://monitor:test123@localhost:5432/monitor_test?sslmode=disable" go test ./... -tags=integration -count=1 -v; \
	else \
		echo "Using existing TEST_DATABASE_URL..."; \
		go test ./... -tags=integration -count=1 -v; \
	fi

# Run load tests (requires test database)
test-load:
	@if [ -z "$$TEST_DATABASE_URL" ]; then \
		echo "Starting test database..." && \
		./scripts/test-db.sh start >/dev/null && \
		echo "Running load tests..." && \
		TEST_DATABASE_URL="postgres://monitor:test123@localhost:5432/monitor_test?sslmode=disable" go test ./... -tags=load -v -timeout=30m; \
	else \
		echo "Using existing TEST_DATABASE_URL..."; \
		go test ./... -tags=load -v -timeout=30m; \
	fi

# Run all tests (unit + integration + load)
test-all: test-unit test-integration

# Generate test coverage report
coverage:
	go test -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report generated: coverage.html"

# Benchmark tests
benchmark:
	go test -bench=. -benchmem ./...

# CI-like testing locally
test-ci-local:
	@echo "Running CI-like tests locally..."
	./scripts/test-ci-local.sh

test-ci-debug:
	@echo "Running CI tests with debugging..."
	./scripts/test-ci-debug.sh

test-ci-minimal:
	@echo "Running minimal CI test..."
	./scripts/test-minimal-ci.sh

tools:
	go install github.com/fullstorydev/grpcurl/cmd/grpcurl@latest

# Keep close to goreleaser_version in woodpecker-std.
GORELEASER_VERSION ?= v2.20.3

# Build all release targets (archives and packages) into dist/ without
# publishing, like the CI release step does for untagged commits.
release-snapshot:
	go run github.com/goreleaser/goreleaser/v2@$(GORELEASER_VERSION) release --snapshot --clean --skip=publish

TAG ?= ""

tag:
	GIT_COMMITTER_DATE="$(git show --format=%aD | head -1)" git tag -a $(TAG)

docker:
	docker build -t harbor.ntppool.org/ntppool/monitor-api:$(TAG) .
	docker push harbor.ntppool.org/ntppool/monitor-api:$(TAG)

sign:
	drone sign --save ntppool/monitor
