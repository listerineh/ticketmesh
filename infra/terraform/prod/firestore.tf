# Mongo for catalog and notifier: Firestore Enterprise with MongoDB
# compatibility, one database shared by both (the free tier covers one
# MongoDB-compatible database per project).
#
# Cost: $0 within the daily free tier (1 GiB stored, 50,000 read units,
# 40,000 write units). Not free: TTL deletes (notifier tickets, catalog's sent
# outbox rows), a few cents at this volume.
resource "google_firestore_database" "mongo" {
  project                             = var.project_id
  name                                = local.name
  location_id                         = var.region
  type                                = "FIRESTORE_NATIVE"
  database_edition                    = "ENTERPRISE"
  mongodb_compatible_data_access_mode = "DATA_ACCESS_MODE_ENABLED"
  delete_protection_state             = "DELETE_PROTECTION_DISABLED"
  deletion_policy                     = "DELETE"

  depends_on = [google_project_service.api]
}

locals {
  # No password: the driver gets a token for the service's own identity from
  # the metadata server (MONGODB-OIDC), and IAM decides (roles/datastore.user).
  mongo_url = join("", [
    "mongodb://${google_firestore_database.mongo.uid}.${var.region}.firestore.goog:443/${local.name}",
    "?loadBalanced=true&tls=true&retryWrites=false",
    "&authMechanism=MONGODB-OIDC&authMechanismProperties=ENVIRONMENT:gcp,TOKEN_RESOURCE:FIRESTORE",
  ])
}

resource "google_project_iam_member" "mongo_users" {
  for_each = { catalog = module.catalog.service_account_member, notifier = module.notifier.service_account_member }

  project = var.project_id
  role    = "roles/datastore.user"
  member  = each.value
}
