.PHONY: test vet lint check up down ps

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
