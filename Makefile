SHELL := /bin/bash
.PHONY: test test-gateway test-identity test-identity-it test-catalog test-catalog-it test-inventory test-inventory-it test-promotions test-promotions-it test-reporting test-reporting-it test-orderstest-orders-it test-payments test-payments-it test-psp-sandbox test-notifier test-notifier-it gen-python up down e2e load load-availability load-orders load-live load-studio load-discovery logs rotate-keys tf-init tf-check image-report scan-images

MONGO_IT_IMAGE := mongo:8.0.4
K6_IMAGE       := grafana/k6:1.8.2
MONGO_IT_NAME  := ticketmesh-mongo-it
MONGO_IT_PORT  := 27018
NOT_MONGO_NAME := ticketmesh-notifier-mongo-it
NOT_MONGO_PORT := 27019
PG_IT_IMAGE    := postgres:17.6-alpine
PG_IT_NAME     := ticketmesh-pg-it
PG_IT_PORT     := 5433
INV_PG_NAME    := ticketmesh-inventory-pg-it
INV_PG_PORT    := 5434
PROMO_PG_NAME  := ticketmesh-promotions-pg-it
PROMO_PG_PORT  := 5437
REP_PG_NAME    := ticketmesh-reporting-pg-it
REP_PG_PORT    := 5438
REP_NATS_NAME  := ticketmesh-reporting-nats-it
REP_NATS_PORT  := 4224
NATS_IT_IMAGE  := nats:2.15.2-alpine
NATS_IT_NAME   := ticketmesh-nats-it
NATS_IT_PORT   := 4223
ORD_PG_NAME    := ticketmesh-orders-pg-it
ORD_PG_PORT    := 5435
PAY_PG_NAME    := ticketmesh-payments-pg-it
PAY_PG_PORT    := 5436

test: test-gateway test-identity test-catalog test-inventory test-promotions test-reporting test-orders test-payments test-psp-sandbox test-notifier

test-gateway:
	cd gateway && go vet ./... && go test -race -count=1 ./...

test-psp-sandbox:
	cd psp-sandbox && go vet ./... && go test -race -count=1 ./...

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

# Integration tests against a throwaway single-node MongoDB replica set
# (the outbox uses transactions, which need one) on 127.0.0.1:27018.
# The container is removed even on failure.
test-catalog-it:
	@docker rm -f $(MONGO_IT_NAME) >/dev/null 2>&1 || true
	docker run -d --rm --name $(MONGO_IT_NAME) -p 127.0.0.1:$(MONGO_IT_PORT):27017 $(MONGO_IT_IMAGE) --replSet rs0 --bind_ip_all >/dev/null
	@for i in $$(seq 1 30); do \
	  docker exec $(MONGO_IT_NAME) mongosh --quiet --eval \
	    'try { rs.status().ok } catch (e) { rs.initiate({_id: "rs0", members: [{_id: 0, host: "127.0.0.1:27017"}]}).ok }' 2>/dev/null | grep -q 1 && break; sleep 1; \
	done
	@for i in $$(seq 1 30); do docker exec $(MONGO_IT_NAME) mongosh --quiet --eval 'db.hello().isWritablePrimary' 2>/dev/null | grep -q true && break; sleep 1; done
	cd catalog && MONGO_TEST_URL='mongodb://127.0.0.1:$(MONGO_IT_PORT)/?retryWrites=false&directConnection=true' npx vitest run; \
	  status=$$?; docker rm -f $(MONGO_IT_NAME) >/dev/null; exit $$status

# Unit tests only, unless the INVENTORY_TEST_* URLs point at real services.
test-inventory:
	cd inventory && go vet ./... && go test -race -count=1 ./...

# Integration tests against a throwaway Postgres (5434) and NATS JetStream (4223).
test-inventory-it:
	@docker rm -f $(INV_PG_NAME) $(NATS_IT_NAME) >/dev/null 2>&1 || true
	docker run -d --rm --name $(INV_PG_NAME) -e POSTGRES_USER=inventory -e POSTGRES_PASSWORD=inventory -e POSTGRES_DB=inventory_test \
	  -p 127.0.0.1:$(INV_PG_PORT):5432 $(PG_IT_IMAGE) >/dev/null
	docker run -d --rm --name $(NATS_IT_NAME) -p 127.0.0.1:$(NATS_IT_PORT):4222 $(NATS_IT_IMAGE) --jetstream >/dev/null
	@for i in $$(seq 1 30); do docker exec $(INV_PG_NAME) pg_isready -U inventory -d inventory_test >/dev/null 2>&1 && break; sleep 1; done
	cd inventory && INVENTORY_TEST_DATABASE_URL='postgres://inventory:inventory@127.0.0.1:$(INV_PG_PORT)/inventory_test?sslmode=disable' \
	  INVENTORY_TEST_NATS_URL='nats://127.0.0.1:$(NATS_IT_PORT)' go test -race -count=1 ./...; \
	  status=$$?; docker rm -f $(INV_PG_NAME) $(NATS_IT_NAME) >/dev/null; exit $$status

# Unit tests only, unless PROMOTIONS_TEST_DATABASE_URL points at a real Postgres.
test-promotions:
	cd promotions && go vet ./... && go test -race -count=1 ./...

# Integration tests against a throwaway Postgres on 127.0.0.1:5437.
test-promotions-it:
	@docker rm -f $(PROMO_PG_NAME) >/dev/null 2>&1 || true
	docker run -d --rm --name $(PROMO_PG_NAME) -e POSTGRES_USER=promotions -e POSTGRES_PASSWORD=promotions -e POSTGRES_DB=promotions_test \
	  -p 127.0.0.1:$(PROMO_PG_PORT):5432 $(PG_IT_IMAGE) >/dev/null
	@for i in $$(seq 1 30); do docker exec $(PROMO_PG_NAME) pg_isready -U promotions -d promotions_test >/dev/null 2>&1 && break; sleep 1; done
	cd promotions && PROMOTIONS_TEST_DATABASE_URL='postgres://promotions:promotions@127.0.0.1:$(PROMO_PG_PORT)/promotions_test?sslmode=disable' \
	  go test -race -count=1 ./...; \
	  status=$$?; docker rm -f $(PROMO_PG_NAME) >/dev/null; exit $$status

# Unit tests only, unless the REPORTING_TEST_* URLs point at real services.
test-reporting:
	cd reporting && go vet ./... && go test -race -count=1 ./...

# Integration tests against a throwaway Postgres (5438) and NATS JetStream (4224).
test-reporting-it:
	@docker rm -f $(REP_PG_NAME) $(REP_NATS_NAME) >/dev/null 2>&1 || true
	docker run -d --rm --name $(REP_PG_NAME) -e POSTGRES_USER=reporting -e POSTGRES_PASSWORD=reporting -e POSTGRES_DB=reporting_test \
	  -p 127.0.0.1:$(REP_PG_PORT):5432 $(PG_IT_IMAGE) >/dev/null
	docker run -d --rm --name $(REP_NATS_NAME) -p 127.0.0.1:$(REP_NATS_PORT):4222 $(NATS_IT_IMAGE) --jetstream >/dev/null
	@for i in $$(seq 1 30); do docker exec $(REP_PG_NAME) pg_isready -U reporting -d reporting_test >/dev/null 2>&1 && break; sleep 1; done
	cd reporting && REPORTING_TEST_DATABASE_URL='postgres://reporting:reporting@127.0.0.1:$(REP_PG_PORT)/reporting_test?sslmode=disable' \
	  REPORTING_TEST_NATS_URL='nats://127.0.0.1:$(REP_NATS_PORT)' go test -race -count=1 ./...; \
	  status=$$?; docker rm -f $(REP_PG_NAME) $(REP_NATS_NAME) >/dev/null; exit $$status

# Python gRPC stubs from contracts/proto, with the protoc bundled in the
# locked grpcio-tools. CI regenerates and fails on any diff.
gen-python:
	cd orders && rm -rf gen/ticketmesh && mkdir -p gen && uv run python -m grpc_tools.protoc -I ../contracts/proto \
	  --python_out=gen --pyi_out=gen --grpc_python_out=gen ../contracts/proto/ticketmesh/inventory/v1/inventory.proto && \
	  for d in gen/ticketmesh gen/ticketmesh/inventory gen/ticketmesh/inventory/v1; do : > $$d/__init__.py; done

# Lint, types and unit tests (integration skips without ORDERS_TEST_DATABASE_URL).
test-orders:
	cd orders && uv run ruff check src tests && uv run ruff format --check src tests && uv run mypy && uv run pytest -q

# Integration tests against a throwaway Postgres on 127.0.0.1:5435.
test-orders-it:
	@docker rm -f $(ORD_PG_NAME) >/dev/null 2>&1 || true
	docker run -d --rm --name $(ORD_PG_NAME) -e POSTGRES_USER=orders -e POSTGRES_PASSWORD=orders -e POSTGRES_DB=orders_test \
	  -p 127.0.0.1:$(ORD_PG_PORT):5432 $(PG_IT_IMAGE) >/dev/null
	@for i in $$(seq 1 30); do docker exec $(ORD_PG_NAME) pg_isready -U orders -d orders_test >/dev/null 2>&1 && break; sleep 1; done
	cd orders && ORDERS_TEST_DATABASE_URL='postgresql+asyncpg://orders:orders@127.0.0.1:$(ORD_PG_PORT)/orders_test' \
	  uv run pytest -v -rs; status=$$?; docker rm -f $(ORD_PG_NAME) >/dev/null; exit $$status

test-payments:
	cd payments && uv run ruff check src tests migrations && uv run ruff format --check src tests migrations && uv run mypy && uv run pytest -q

# Integration tests against a throwaway Postgres on 127.0.0.1:5436.
test-payments-it:
	@docker rm -f $(PAY_PG_NAME) >/dev/null 2>&1 || true
	docker run -d --rm --name $(PAY_PG_NAME) -e POSTGRES_USER=payments -e POSTGRES_PASSWORD=payments -e POSTGRES_DB=payments_test \
	  -p 127.0.0.1:$(PAY_PG_PORT):5432 $(PG_IT_IMAGE) >/dev/null
	@for i in $$(seq 1 30); do docker exec $(PAY_PG_NAME) pg_isready -U payments -d payments_test >/dev/null 2>&1 && break; sleep 1; done
	cd payments && PAYMENTS_TEST_DATABASE_URL='postgresql+asyncpg://payments:payments@127.0.0.1:$(PAY_PG_PORT)/payments_test' \
	  uv run pytest -v -rs; status=$$?; docker rm -f $(PAY_PG_NAME) >/dev/null; exit $$status

test-notifier:
	cd notifier && npm run typecheck && npx vitest run

# Integration tests against a throwaway MongoDB on 127.0.0.1:27019 (no
# transactions needed: each notification is one atomic insert).
test-notifier-it:
	@docker rm -f $(NOT_MONGO_NAME) >/dev/null 2>&1 || true
	docker run -d --rm --name $(NOT_MONGO_NAME) -p 127.0.0.1:$(NOT_MONGO_PORT):27017 $(MONGO_IT_IMAGE) >/dev/null
	@for i in $$(seq 1 30); do docker exec $(NOT_MONGO_NAME) mongosh --quiet --eval 'db.hello().isWritablePrimary' 2>/dev/null | grep -q true && break; sleep 1; done
	cd notifier && MONGO_TEST_URL='mongodb://127.0.0.1:$(NOT_MONGO_PORT)/?retryWrites=false&directConnection=true' npx vitest run; \
	  status=$$?; docker rm -f $(NOT_MONGO_NAME) >/dev/null; exit $$status

# Load test of the seat-hold path (load/holds.js). Starts the stack with the
# per-IP rate limit off (load/compose.load.yml), runs k6 inside the Compose
# network and writes load/results/. A `docker stats` snapshot is taken at
# 130 s, while the ramp is near its peak, to show which container saturates.
# The services' logs are saved before the stack is restored: restoring
# recreates the gateway, and its logs go with it.
load:
	docker compose -f docker-compose.yml -f load/compose.load.yml up -d --build --wait
	@mkdir -p load/results
	@(sleep 130; docker stats --no-stream --format '{{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}' > load/results/stats-at-130s.txt) &
	docker run --rm -i --network ticketmesh_default -v "$(CURDIR)/load:/load" -e BASE_URL=http://gateway:8080 \
	  $(K6_IMAGE) run --summary-export=/load/results/summary.json /load/holds.js 2>&1 | tee load/results/k6.txt; \
	  status=$${PIPESTATUS[0]}; \
	  docker compose logs --no-color --no-log-prefix gateway inventory inventory-sidecar > load/results/services.log 2>&1; \
	  docker compose -f docker-compose.yml up -d --wait >/dev/null; exit $$status

# Load test of the seat-map read (load/availability.js, phase 12): 200 availability reads/s
# for 60 s on a 2,000-seat event, inside the Compose network, rate limits off.
load-availability:
	docker compose -f docker-compose.yml -f load/compose.load.yml up -d --build --wait
	@mkdir -p load/results
	docker run --rm -i --network ticketmesh_default -v "$(CURDIR)/load:/load" -e BASE_URL=http://gateway:8080 \
	  $(K6_IMAGE) run --summary-export=/load/results/availability-summary.json /load/availability.js 2>&1 | tee load/results/availability-k6.txt; \
	  status=$${PIPESTATUS[0]}; \
	  docker compose -f docker-compose.yml up -d --wait >/dev/null; exit $$status

# Load test of the buyer's order list (load/orders.js, slice e): 100 first-page reads/s for
# 60 s of one buyer's 25 orders, inside the Compose network, rate limits off.
load-orders:
	docker compose -f docker-compose.yml -f load/compose.load.yml up -d --build --wait
	@mkdir -p load/results
	docker run --rm -i --network ticketmesh_default -v "$(CURDIR)/load:/load" -e BASE_URL=http://gateway:8080 \
	  $(K6_IMAGE) run --summary-export=/load/results/orders-summary.json /load/orders.js 2>&1 | tee load/results/orders-k6.txt; \
	  status=$${PIPESTATUS[0]}; \
	  docker compose -f docker-compose.yml up -d --wait >/dev/null; exit $$status

# Load test of the Studio's reads (load/studio.js, TicketStudio Checkpoint F3): 50 businesses
# for 60 s, each renewing its session and reading its first page of 20 events, about 100 of
# each a second; refresh p95 <= 150 ms, list p95 <= 200 ms, no errors, no session lost.
load-studio:
	docker compose -f docker-compose.yml -f load/compose.load.yml up -d --build --wait
	@mkdir -p load/results
	docker run --rm -i --network ticketmesh_default -v "$(CURDIR)/load:/load" -e BASE_URL=http://gateway:8080 \
	  $(K6_IMAGE) run --summary-export=/load/results/studio-summary.json /load/studio.js 2>&1 | tee load/results/studio-k6.txt; \
	  status=$${PIPESTATUS[0]}; \
	  docker compose -f docker-compose.yml up -d --wait >/dev/null; exit $$status

# Load test of the storefront's discovery reads (load/discovery.js, TicketStudio F4 a4): 300
# published events in 10 cities, then 200 public reads a second for 60 s (120 of one city's
# events, 40 of every city's, 40 of the cities on sale); p95 <= 150 ms each, no errors.
load-discovery:
	docker compose -f docker-compose.yml -f load/compose.load.yml up -d --build --wait
	@mkdir -p load/results
	docker run --rm -i --network ticketmesh_default -v "$(CURDIR)/load:/load" -e BASE_URL=http://gateway:8080 \
	  $(K6_IMAGE) run --summary-export=/load/results/discovery-summary.json /load/discovery.js 2>&1 | tee load/results/discovery-k6.txt; \
	  status=$${PIPESTATUS[0]}; \
	  docker compose -f docker-compose.yml up -d --wait >/dev/null; exit $$status

# Load test of an event's live channel (load/live.js, TicketStudio f3): 500 anonymous sockets
# on one event while a buyer holds and releases 10 times a second; every page must see all
# 300 changes in order, delivered in p99 < 1 s. Rate limits off, per-client socket cap raised.
load-live:
	docker compose -f docker-compose.yml -f load/compose.load.yml up -d --build --wait
	@mkdir -p load/results
	docker run --rm -i --network ticketmesh_default -v "$(CURDIR)/load:/load" -e BASE_URL=http://gateway:8080 \
	  $(K6_IMAGE) run --summary-export=/load/results/live-summary.json /load/live.js 2>&1 | tee load/results/live-k6.txt; \
	  status=$${PIPESTATUS[0]}; \
	  docker compose -f docker-compose.yml up -d --wait >/dev/null; exit $$status

TF_DIRS    := infra/terraform/bootstrap infra/terraform/prod infra/terraform/modules/network infra/terraform/modules/data infra/terraform/modules/service infra/terraform/modules/messaging
TF_TESTED  := infra/terraform/modules/network infra/terraform/modules/data infra/terraform/modules/service infra/terraform/modules/messaging infra/terraform/prod

# Downloads providers (and tflint's bundled ruleset); no backend, no credentials.
tf-init:
	@for d in $(TF_DIRS); do terraform -chdir=$$d init -backend=false -input=false || exit 1; done
	tflint --init --config=$(CURDIR)/infra/terraform/.tflint.hcl

# Static checks plus terraform test on mock providers: nothing reaches GCP.
tf-check:
	terraform fmt -recursive -check infra/terraform
	@for d in $(TF_DIRS); do terraform -chdir=$$d validate || exit 1; done
	@for d in $(TF_DIRS); do tflint --chdir=$$d --config=$(CURDIR)/infra/terraform/.tflint.hcl || exit 1; done
	trivy config --exit-code 1 --quiet infra/terraform
	@for d in $(TF_TESTED); do terraform -chdir=$$d test || exit 1; done

up:
	docker compose up -d --build --wait
	scripts/check-images.sh

# ADR 0012's baseline: image sizes and build times (ARGS=--no-cold skips the cold build).
image-report:
	scripts/image-report.sh $(ARGS)

down:
	docker compose down -v

e2e: up
	cd e2e && GATEWAY_URL=http://localhost:8080 JAEGER_URL=http://localhost:16686 PROMETHEUS_URL=http://localhost:9090 go test -count=1 -v ./...

logs:
	docker compose logs -f gateway auth catalog-sidecar catalog inventory-sidecar inventory

# Trivy on the Dockerfiles and on the images `make up` built; SBOMs in sbom/ (ADR 0012).
scan-images:
	scripts/scan-images.sh
