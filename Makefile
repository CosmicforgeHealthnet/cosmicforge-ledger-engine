.PHONY: init-local lock local-up local-down seed test test-db test-load integration lint build logs
init-local:
	python3 scripts/init-local.py
lock:
	docker run --rm --user "$(shell id -u):$(shell id -g)" -e GOCACHE=/tmp/go-cache -e GOPATH=/tmp/gopath -v "$(CURDIR):/src" -w /src golang:1.26.12-bookworm sh -c 'go mod tidy && gofmt -w cmd internal migrations tests'
local-up: init-local
	docker compose up -d --build
local-down:
	docker compose down
seed:
	@mkdir -p .local
	@chmod 700 .local
	@umask 077; docker compose run --rm -T seed > .local/tenant.json
	@echo "Local credentials written to .local/tenant.json (never commit)."
test:
	go test -p 1 -race ./...
# Runs every test against disposable PostgreSQL and Redis containers. Needs only Docker.
test-db:
	docker compose -f compose.test.yaml run --rm test; status=$$?; docker compose -f compose.test.yaml down; exit $$status
# Runs the real API and worker under load and with failures, for about 6 minutes. docs/LOAD.md explains it. Close other programs first.
test-load:
	docker compose -f compose.test.yaml run --rm -e LOAD_TEST=true -e LOAD_TIME=$${LOAD_TIME:-1m} test bash -euc 'APP_ENV=local DATABASE_URL="$$TEST_MIGRATOR_URL" go run ./cmd/migrate; go test -count=1 -v -timeout 20m ./tests/load'; status=$$?; docker compose -f compose.test.yaml down; exit $$status
integration:
	python3 scripts/smoke.py
lint:
	go vet ./...
	govulncheck ./...
build:
	go build ./cmd/...
logs:
	docker compose logs -f api worker
