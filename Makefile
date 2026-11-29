.PHONY: test test-gateway test-catalog up down e2e logs

test: test-gateway test-catalog

test-gateway:
	cd gateway && go vet ./... && go test -race -count=1 ./...

# Integration tests run when MONGO_TEST_URL points at a real MongoDB, e.g.
# MONGO_TEST_URL='mongodb://localhost:27017/?retryWrites=false' make test-catalog
test-catalog:
	cd catalog && npm run typecheck && npx vitest run

up:
	docker compose up -d --build --wait

down:
	docker compose down -v

e2e: up
	cd e2e && GATEWAY_URL=http://localhost:8080 go test -count=1 -v ./...

logs:
	docker compose logs -f gateway catalog
