.PHONY: test test-gateway test-identity test-identity-it test-catalog test-catalog-it up down e2e logs rotate-keys

MONGO_IT_IMAGE := mongo:8.0.4
MONGO_IT_NAME  := ticketmesh-mongo-it
MONGO_IT_PORT  := 27018
PG_IT_IMAGE    := postgres:17.6-alpine
PG_IT_NAME     := ticketmesh-pg-it
PG_IT_PORT     := 5433

test: test-gateway test-identity test-catalog

test-gateway:
	cd gateway && go vet ./... && go test -race -count=1 ./...

# Unit tests only, unless IDENTITY_TEST_DATABASE_URL points at a real Postgres.
test-identity:
	cd identity && go vet ./... && go test -race -count=1 ./...

# Integration tests against a throwaway Postgres on 127.0.0.1:5433.
test-identity-it:
	@docker rm -f $(PG_IT_NAME) >/dev/null 2>&1 || true
	docker run -d --rm --name $(PG_IT_NAME) -e POSTGRES_USER=auth -e POSTGRES_PASSWORD=auth -e POSTGRES_DB=auth_test \
	  -p 127.0.0.1:$(PG_IT_PORT):5432 $(PG_IT_IMAGE) >/dev/null
	@for i in $$(seq 1 30); do docker exec $(PG_IT_NAME) pg_isready -U auth -d auth_test >/dev/null 2>&1 && break; sleep 1; done
	cd identity && IDENTITY_TEST_DATABASE_URL='postgres://auth:auth@127.0.0.1:$(PG_IT_PORT)/auth_test?sslmode=disable' \
	  go test -race -count=1 ./...; status=$$?; docker rm -f $(PG_IT_NAME) >/dev/null; exit $$status

# Adds a new signing key. Auth picks it up within AUTH_KEYS_RELOAD (1m); the
# old key keeps verifying until its file is removed.
rotate-keys:
	docker compose run --rm auth-keygen keygen -dir /keys

# Unit tests only, unless MONGO_TEST_URL points at a real MongoDB.
test-catalog:
	cd catalog && npm run typecheck && npx vitest run

# Integration tests against a throwaway MongoDB on the host (port 27018, so it
# never collides with a local mongod). The container is removed even on failure.
test-catalog-it:
	@docker rm -f $(MONGO_IT_NAME) >/dev/null 2>&1 || true
	docker run -d --rm --name $(MONGO_IT_NAME) -p 127.0.0.1:$(MONGO_IT_PORT):27017 $(MONGO_IT_IMAGE) >/dev/null
	@for i in $$(seq 1 30); do \
	  docker exec $(MONGO_IT_NAME) mongosh --quiet --eval 'db.adminCommand("ping").ok' >/dev/null 2>&1 && break; sleep 1; \
	done
	cd catalog && MONGO_TEST_URL='mongodb://127.0.0.1:$(MONGO_IT_PORT)/?retryWrites=false' npx vitest run; \
	  status=$$?; docker rm -f $(MONGO_IT_NAME) >/dev/null; exit $$status

up:
	docker compose up -d --build --wait

down:
	docker compose down -v

e2e: up
	cd e2e && GATEWAY_URL=http://localhost:8080 JAEGER_URL=http://localhost:16686 PROMETHEUS_URL=http://localhost:9090 go test -count=1 -v ./...

logs:
	docker compose logs -f gateway auth catalog-sidecar catalog
