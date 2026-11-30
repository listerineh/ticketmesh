# Mock Google provider (no credentials, nothing created). The random provider
# is real: its ephemeral passwords are generated locally and discarded.
mock_provider "google" {
  override_resource {
    target = google_compute_address.postgres
    values = { address = "10.10.0.2" }
  }
  # IAM members are validated even on a mock: give the account a real shape.
  override_resource {
    target = google_service_account.postgres
    values = {
      email  = "tm-postgres@p.iam.gserviceaccount.com"
      member = "serviceAccount:tm-postgres@p.iam.gserviceaccount.com"
    }
  }
}

variables {
  name           = "tm"
  project_id     = "p"
  region         = "us-central1"
  zone           = "us-central1-a"
  subnetwork     = "projects/p/regions/us-central1/subnetworks/tm-vms"
  postgres_image = "us-central1-docker.pkg.dev/p/dockerhub/library/postgres:17.6-alpine"
}

run "free_tier_shape" {
  assert {
    condition     = google_compute_instance.postgres.machine_type == "e2-micro"
    error_message = "Only an e2-micro is free."
  }
  assert {
    condition     = google_compute_instance.postgres.boot_disk[0].initialize_params[0].type == "pd-standard" && google_compute_disk.pgdata.type == "pd-standard"
    error_message = "The free disk allowance is standard persistent disk only."
  }
  assert {
    condition     = google_compute_instance.postgres.boot_disk[0].initialize_params[0].size + google_compute_disk.pgdata.size <= 30
    error_message = "Boot + data disk must fit the 30 GB free tier."
  }
}

run "no_public_ip_and_hardened" {
  assert {
    condition     = length(google_compute_instance.postgres.network_interface[0].access_config) == 0
    error_message = "The Postgres VM must not have an external IP."
  }
  assert {
    condition     = google_compute_instance.postgres.network_interface[0].network_ip == "10.10.0.2"
    error_message = "The VM must use the reserved internal address the DSNs point to."
  }
  assert {
    condition     = google_compute_instance.postgres.shielded_instance_config[0].enable_secure_boot
    error_message = "Shielded VM secure boot must be on."
  }
  assert {
    condition     = google_compute_instance.postgres.metadata["enable-oslogin"] == "TRUE" && google_compute_instance.postgres.metadata["block-project-ssh-keys"] == "TRUE"
    error_message = "SSH must go through OS Login only."
  }
}

run "user_data_names_secrets_but_holds_no_password" {
  assert {
    condition     = strcontains(google_compute_instance.postgres.metadata["user-data"], "orders:tm-orders-database-url")
    error_message = "The VM must learn which secret holds each DSN."
  }
  assert {
    condition     = !strcontains(google_compute_instance.postgres.metadata["user-data"], "postgres://orders:")
    error_message = "user-data must not contain a DSN."
  }
}

run "one_dsn_secret_per_database" {
  assert {
    condition     = toset(keys(google_secret_manager_secret.database_url)) == toset(["auth", "inventory", "orders", "payments"])
    error_message = "Each service needs its own DSN secret."
  }
  assert {
    condition     = length(google_secret_manager_secret_iam_member.postgres_reads) == 4
    error_message = "The VM reads exactly its 4 DSN secrets; the superuser password never leaves it."
  }
}

run "backups_are_private_and_append_only" {
  assert {
    condition     = google_storage_bucket.backups.public_access_prevention == "enforced"
    error_message = "The backups bucket must never be public."
  }
  assert {
    condition     = google_storage_bucket_iam_member.postgres_writes_backups.role == "roles/storage.objectCreator"
    error_message = "The VM may create backups, not read or delete them."
  }
  assert {
    condition     = one(google_storage_bucket.backups.lifecycle_rule[0].condition).age == 14
    error_message = "Backups expire after 14 days by default."
  }
}

run "paid_region_is_refused" {
  command = plan

  variables {
    region = "europe-west1"
    zone   = "europe-west1-b"
  }

  expect_failures = [var.region]
}

run "disk_over_the_free_tier_is_refused" {
  command = plan

  variables {
    data_disk_gb = 50
  }

  expect_failures = [var.data_disk_gb]
}
