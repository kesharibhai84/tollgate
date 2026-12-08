.PHONY: test vet lint check up down ps

# Store integration tests run against the local Postgres (make up first).
TOLLGATE_TEST_DATABASE_URL ?= postgres://tollgate:tollgate-dev-only@127.0.0.1:5432/tollgate?sslmode=disable
export TOLLGATE_TEST_DATABASE_URL
# Rate limit and budget tests use Redis database 15, away from local data.
TOLLGATE_TEST_REDIS_URL ?= redis://127.0.0.1:6379/15
export TOLLGATE_TEST_REDIS_URL

test:            ## unit tests with the race detector
	go test -race ./...

vet:
	go vet ./...

lint:            ## staticcheck, version pinned via the tool directive in go.mod
	go tool staticcheck ./...

check: vet lint test

up:              ## start local dependencies and wait until healthy
	docker compose up -d --wait

down:
	docker compose down

ps:
	docker compose ps
