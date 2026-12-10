# Auth's secrets, generated at apply and written with secret_data_wo: none of
# the values is ever in state.
#
# Cost: Secret Manager gives 6 active versions free per billing account; the 4
# DSNs (modules/data) plus these 4 make 8, so 2 are billed at $0.06 each:
# about $0.12/month.

locals {
  auth_secrets = toset(["auth-signing-key", "orders-client-secret", "auth-seed-clients", "auth-seed-organizer"])
}

ephemeral "tls_private_key" "auth_signing" {
  algorithm = "RSA"
  rsa_bits  = 2048 # identity/internal/token: MinRSABits
}

# The orders service client: orders sends it, auth stores its hash at boot.
ephemeral "random_password" "orders_client" {
  length  = 32
  special = false
}

# The demo organizer, a member of a sample business (ADR 0010) that can publish events. Read it with
# gcloud secrets versions access latest --secret=ticketmesh-auth-seed-organizer
ephemeral "random_password" "organizer" {
  length  = 24
  special = false
}

#trivy:ignore:GCP-0068 Google-managed encryption; a CMEK key is billed monthly.
resource "google_secret_manager_secret" "auth" {
  for_each = local.auth_secrets

  project   = var.project_id
  secret_id = "${local.name}-${each.value}"

  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }

  depends_on = [google_project_service.api]
}

resource "google_secret_manager_secret_version" "auth_signing_key" {
  secret                 = google_secret_manager_secret.auth["auth-signing-key"].id
  secret_data_wo         = ephemeral.tls_private_key.auth_signing.private_key_pem_pkcs8
  secret_data_wo_version = var.password_version
}

resource "google_secret_manager_secret_version" "orders_client_secret" {
  secret                 = google_secret_manager_secret.auth["orders-client-secret"].id
  secret_data_wo         = ephemeral.random_password.orders_client.result
  secret_data_wo_version = var.password_version
}

# AUTH_DEV_SEED_CLIENTS: auth ensures the orders client exists at boot. The
# only way to register a service client today; ADR 0009 records it.
resource "google_secret_manager_secret_version" "auth_seed_clients" {
  secret                 = google_secret_manager_secret.auth["auth-seed-clients"].id
  secret_data_wo         = "orders:${ephemeral.random_password.orders_client.result}"
  secret_data_wo_version = var.password_version
}

resource "google_secret_manager_secret_version" "auth_seed_organizer" {
  secret                 = google_secret_manager_secret.auth["auth-seed-organizer"].id
  secret_data_wo         = "organizer@ticketmesh.demo:${ephemeral.random_password.organizer.result}"
  secret_data_wo_version = var.password_version
}
