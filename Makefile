.PHONY: test vet lint check up down ps cluster eval-cache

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

cluster:         ## three gateway replicas behind nginx on 127.0.0.1:8088
	docker compose --profile cluster up -d --build --wait

down:
	docker compose --profile cluster down

ps:
	docker compose ps

eval-cache:      ## semantic cache threshold eval (needs Ollama: nomic-embed-text, mxbai-embed-large, bge-m3)
	go run ./eval/semantic-cache
