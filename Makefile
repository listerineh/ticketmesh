.PHONY: test test-gateway test-catalog test-catalog-it up down e2e logs

MONGO_IT_IMAGE := mongo:8.0.4
MONGO_IT_NAME  := ticketmesh-mongo-it
MONGO_IT_PORT  := 27018

test: test-gateway test-catalog

test-gateway:
	cd gateway && go vet ./... && go test -race -count=1 ./...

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
	docker compose logs -f gateway catalog
