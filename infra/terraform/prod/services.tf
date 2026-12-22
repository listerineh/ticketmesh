# The seven services on Cloud Run. Ports and policies mirror docker-compose.yml;
# what differs on GCP: Pub/Sub instead of NATS (*_BUS=pubsub), the sidecar
# admits Google OIDC on /internal, and URLs are run.app (locals.tf).
# Cost: modules/service (one shared free tier, scale to zero).

locals {
  db_secret = module.data.database_url_secret_ids
}

# The one public entry point. WebSockets to the notifier pass through it, so
# its request timeout is Cloud Run's maximum.
module "gateway" {
  source = "../modules/service"

  name            = "${local.name}-gateway"
  project_id      = var.project_id
  region          = var.region
  subnetwork      = module.network.run_subnet_id
  image           = local.image.gateway
  port            = 8080
  public          = true
  timeout_seconds = 3600

  env = merge(local.otel_off, {
    GATEWAY_ADDR = ":8080"
    GATEWAY_ROUTES = join(",", [
      "/v1/events=${local.url.catalog}",
      "/v1/business=${local.url.catalog}",
      "/v1/inventory=${local.url.inventory}",
      "/v1/orders=${local.url.orders}",
      "/v1/notifications=${local.url.notifier}",
      "/v1/auth=${local.url.auth}",
      "/v1/admin=${local.url.auth}",
      "/v1/admin/events=${local.url.catalog}",
      "/v1/admin/events/*/refunds=${local.url.orders}",
      "/v1/admin/audit=${local.url.catalog}",
      "/.well-known=${local.url.auth}",
    ])
    GATEWAY_UPSTREAM_TIMEOUT      = "5s"
    GATEWAY_REQUEST_TIMEOUT       = "10s"
    GATEWAY_DRAIN_DELAY           = "1s"
    GATEWAY_RATELIMIT_WRITE_RPS   = "100"
    GATEWAY_RATELIMIT_WRITE_BURST = "200"
    GATEWAY_RATELIMIT_READ_RPS    = "200"
    GATEWAY_RATELIMIT_READ_BURST  = "400"
    GATEWAY_RATELIMIT_VISIT_RPS   = "200"
    GATEWAY_RATELIMIT_VISIT_BURST = "400"
    GATEWAY_BREAKER_WINDOW        = "10s"
    GATEWAY_BREAKER_MIN_REQUESTS  = "20"
    GATEWAY_BREAKER_FAILURE_RATIO = "0.5"
    GATEWAY_BREAKER_OPEN_FOR      = "5s"
  })
}

# Issues tokens; no sidecar (it is the token authority). Internal: reached via
# the gateway and by the sidecars for the JWKS.
module "auth" {
  source = "../modules/service"

  name       = "${local.name}-auth"
  project_id = var.project_id
  region     = var.region
  subnetwork = module.network.run_subnet_id
  image      = local.image.identity
  command    = ["/auth"]
  port       = 8080

  env = merge(local.otel_off, {
    AUTH_ADDR              = ":8080"
    AUTH_KEYS_DIR          = "/keys"
    AUTH_ISSUER            = local.url.auth
    AUTH_AUDIENCE          = "ticketmesh"
    AUTH_TOKEN_TTL         = "15m"
    AUTH_SERVICE_TOKEN_TTL = "5m"
    AUTH_REFRESH_TTL       = "720h"
    AUTH_REFRESH_GRACE     = "5s"
    AUTH_DRAIN_DELAY       = "1s"
  })
  secret_env = {
    AUTH_DATABASE_URL       = local.db_secret.auth
    AUTH_DEV_SEED_CLIENTS   = google_secret_manager_secret.auth["auth-seed-clients"].secret_id
    AUTH_DEV_SEED_ORGANIZER = google_secret_manager_secret.auth["auth-seed-organizer"].secret_id
  }
  secret_file = {
    mount_path = "/keys"
    file       = "signing.pem"
    secret     = google_secret_manager_secret.auth["auth-signing-key"].secret_id
  }

  depends_on = [
    module.data, # DSN secret versions must exist before the revision starts
    google_secret_manager_secret_version.auth_signing_key,
    google_secret_manager_secret_version.auth_seed_clients,
    google_secret_manager_secret_version.auth_seed_organizer,
  ]
}

module "catalog" {
  source = "../modules/service"

  name       = "${local.name}-catalog"
  project_id = var.project_id
  region     = var.region
  subnetwork = module.network.run_subnet_id
  image      = local.image.catalog
  port       = 3000

  env = merge(local.otel_off, {
    CATALOG_HOST           = "127.0.0.1"
    CATALOG_PORT           = "3000"
    CATALOG_BUS            = "pubsub"
    PUBSUB_PROJECT         = var.project_id
    MONGO_URL              = local.mongo_url
    MONGO_DB               = local.name
    CATALOG_DRAIN_DELAY_MS = "1000"
  })

  sidecar = {
    image   = local.image.identity
    command = ["/sidecar"]
    env = merge(local.sidecar_common, {
      SIDECAR_GOOGLE_AUDIENCE = local.url.catalog
      SIDECAR_POLICY          = "GET /v1/events=public;POST /v1/events=role:business;PATCH /v1/events=role:business;GET /v1/business=role:business;POST /v1/business=role:business;PUT /v1/business=role:business;GET /v1/admin=role:admin;POST /v1/admin=role:admin;${local.internal_routes}"
    })
  }
}

# HTTP and gRPC on Cloud Run's single port: h2c end to end, and the sidecar
# splits by protocol (SIDECAR_GRPC_UPSTREAM without SIDECAR_GRPC_ADDR).
module "inventory" {
  source = "../modules/service"

  name       = "${local.name}-inventory"
  project_id = var.project_id
  region     = var.region
  subnetwork = module.network.run_subnet_id
  image      = local.image.inventory
  port       = 8082

  env = merge(local.otel_off, {
    INVENTORY_ADDR        = "127.0.0.1:8082"
    INVENTORY_GRPC_ADDR   = "127.0.0.1:9090"
    INVENTORY_BUS         = "pubsub"
    PUBSUB_PROJECT        = var.project_id
    INVENTORY_HOLD_TTL    = "10m"
    INVENTORY_DRAIN_DELAY = "1s"
  })
  secret_env = { INVENTORY_DATABASE_URL = local.db_secret.inventory }

  depends_on = [module.data] # its DSN secret version must exist first

  sidecar = {
    image   = local.image.identity
    command = ["/sidecar"]
    http2   = true
    env = merge(local.sidecar_common, {
      SIDECAR_GOOGLE_AUDIENCE = local.url.inventory
      SIDECAR_GRPC_UPSTREAM   = "http://127.0.0.1:9090"
      SIDECAR_POLICY = join(";", [
        "GET /v1/inventory=public",
        "POST /v1/inventory/holds=role:buyer",
        "GET /v1/inventory/holds=authenticated",
        "DELETE /v1/inventory/holds=authenticated",
        "POST /ticketmesh.inventory.v1.InventoryService=role:service",
        local.internal_routes,
      ])
    })
  }
}

module "orders" {
  source = "../modules/service"

  name       = "${local.name}-orders"
  project_id = var.project_id
  region     = var.region
  subnetwork = module.network.run_subnet_id
  image      = local.image.orders
  port       = 8083

  env = merge(local.otel_off, {
    ORDERS_HOST                  = "127.0.0.1"
    ORDERS_PORT                  = "8083"
    ORDERS_BUS                   = "pubsub"
    ORDERS_PUBSUB_PROJECT        = var.project_id
    ORDERS_INVENTORY_GRPC_TARGET = "${local.host.inventory}:443"
    ORDERS_INVENTORY_GRPC_TLS    = "true"
    ORDERS_AUTH_TOKEN_URL        = "${local.url.auth}/v1/auth/token"
    ORDERS_CATALOG_URL           = local.url.catalog # the event an order names (b5a)
    ORDERS_CLIENT_ID             = "orders"
    ORDERS_DRAIN_DELAY_S         = "1"
  })
  secret_env = {
    ORDERS_DATABASE_URL  = local.db_secret.orders
    ORDERS_CLIENT_SECRET = google_secret_manager_secret.auth["orders-client-secret"].secret_id
  }

  sidecar = {
    image   = local.image.identity
    command = ["/sidecar"]
    env = merge(local.sidecar_common, {
      SIDECAR_GOOGLE_AUDIENCE = local.url.orders
      SIDECAR_POLICY          = "POST /v1/orders=role:buyer;GET /v1/orders=authenticated;GET /v1/admin=role:admin;${local.internal_routes}"
    })
  }

  depends_on = [module.data, google_secret_manager_secret_version.orders_client_secret]
}

# Locally payments has no HTTP API and no sidecar; on GCP Pub/Sub pushes to
# it, so the sidecar fronts its /internal routes and nothing else.
module "payments" {
  source = "../modules/service"

  name       = "${local.name}-payments"
  project_id = var.project_id
  region     = var.region
  subnetwork = module.network.run_subnet_id
  image      = local.image.payments
  port       = 8084

  env = merge(local.otel_off, {
    PAYMENTS_HOST           = "127.0.0.1"
    PAYMENTS_PORT           = "8084"
    PAYMENTS_BUS            = "pubsub"
    PAYMENTS_PUBSUB_PROJECT = var.project_id
    PAYMENTS_DRAIN_DELAY_S  = "1"
  })
  secret_env = { PAYMENTS_DATABASE_URL = local.db_secret.payments }

  depends_on = [module.data] # its DSN secret version must exist first

  sidecar = {
    image   = local.image.identity
    command = ["/sidecar"]
    env = merge(local.sidecar_common, {
      SIDECAR_GOOGLE_AUDIENCE = local.url.payments
      SIDECAR_POLICY          = local.internal_routes
    })
  }
}

# One instance: with no NATS on GCP the live push is in-process, so every
# socket must be on the instance that receives the Pub/Sub push (ADR 0009).
module "notifier" {
  source = "../modules/service"

  name            = "${local.name}-notifier"
  project_id      = var.project_id
  region          = var.region
  subnetwork      = module.network.run_subnet_id
  image           = local.image.notifier
  port            = 3001
  max_instances   = 1
  timeout_seconds = 3600

  env = merge(local.otel_off, {
    NOTIFIER_HOST           = "127.0.0.1"
    NOTIFIER_PORT           = "3001"
    NOTIFIER_BUS            = "pubsub"
    MONGO_URL               = local.mongo_url
    MONGO_DB                = local.name
    NOTIFIER_DRAIN_DELAY_MS = "1000"
  })

  sidecar = {
    image   = local.image.identity
    command = ["/sidecar"]
    env = merge(local.sidecar_common, {
      SIDECAR_GOOGLE_AUDIENCE = local.url.notifier
      SIDECAR_POLICY = join(";", [
        "POST /v1/notifications/ws-ticket=role:buyer",
        "GET /v1/notifications/ws=public",
        "GET /v1/notifications/events=public",
        "GET /v1/notifications=role:buyer",
        "POST /internal/pubsub=google",
      ])
    })
  }
}
