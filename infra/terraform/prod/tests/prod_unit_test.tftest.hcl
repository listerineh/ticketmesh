# The whole prod root on a mock Google provider: wiring, not behaviour.
# random and tls are real (their ephemeral values are generated and discarded).
mock_provider "google" {
  mock_resource "google_service_account" {
    defaults = {
      email  = "svc@p.iam.gserviceaccount.com"
      member = "serviceAccount:svc@p.iam.gserviceaccount.com"
    }
  }
  override_data {
    target = data.google_project.this
    values = { number = "123456789" }
  }
  override_data {
    target = module.messaging.data.google_project.this
    values = { number = "123456789" }
  }
}

variables {
  project_id = "p"
  image_tag  = "abc123"
}

run "urls_are_deterministic_run_app_names" {
  assert {
    condition     = output.service_urls.inventory == "https://ticketmesh-inventory-123456789.us-central1.run.app"
    error_message = "URLs must follow https://<service>-<project number>.<region>.run.app."
  }
  assert {
    condition     = length(output.service_urls) == 7
    error_message = "Seven services."
  }
}

run "each_publisher_publishes_to_its_own_topic_only" {
  assert {
    condition     = toset(keys(google_pubsub_topic_iam_member.publishes)) == toset(["catalog", "inventory", "orders", "payments"])
    error_message = "Only catalog, inventory, orders and payments publish."
  }
  assert {
    condition     = alltrue([for k, m in google_pubsub_topic_iam_member.publishes : m.role == "roles/pubsub.publisher"])
    error_message = "Publishers get publisher, nothing more."
  }
}

run "only_catalog_and_notifier_reach_firestore" {
  assert {
    condition     = toset(keys(google_project_iam_member.mongo_users)) == toset(["catalog", "notifier"])
    error_message = "Only the two Mongo users may reach Firestore."
  }
  assert {
    condition     = google_firestore_database.mongo.database_edition == "ENTERPRISE" && google_firestore_database.mongo.mongodb_compatible_data_access_mode == "DATA_ACCESS_MODE_ENABLED"
    error_message = "Mongo compatibility needs the Enterprise edition."
  }
}

run "auth_secrets_are_the_four_expected" {
  assert {
    condition = toset([for s in google_secret_manager_secret.auth : s.secret_id]) == toset([
      "ticketmesh-auth-signing-key", "ticketmesh-orders-client-secret",
      "ticketmesh-auth-seed-clients", "ticketmesh-auth-seed-organizer",
    ])
    error_message = "Auth needs exactly its signing key, the orders client and the two seeds."
  }
}

run "an_invalid_image_tag_is_refused" {
  command = plan

  variables {
    image_tag = "not a tag"
  }

  expect_failures = [var.image_tag]
}
