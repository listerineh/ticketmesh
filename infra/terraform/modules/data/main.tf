# Postgres for auth, inventory, orders and payments: one container on the
# free-tier e2-micro, instead of Cloud SQL (the smallest instance is billed
# around the clock). Mongo moves to Firestore Enterprise in a later step.
#
# Cost at the free tier: $0.
#   e2-micro VM ............ 1 per month free in us-west1/us-central1/us-east1
#   boot 10 GB + data 10 GB  30 GB-month of standard disk free
#   backups bucket ......... 5 GB-month free in those regions
#   5 secret versions ...... 6 active versions free (each new one: $0.06/month)
#   internal static IP ..... free
# Not free if exceeded: a second e2-micro, more than 30 GB of disk, egress.

locals {
  admin_secret = "${var.name}-pg-admin-password"
  url_secrets  = { for d in var.databases : d => "${var.name}-${d}-database-url" }
}

# ---- service account: reads its own secrets, writes backups, writes logs ----

resource "google_service_account" "postgres" {
  project      = var.project_id
  account_id   = "${var.name}-postgres"
  display_name = "Postgres VM"
}

resource "google_project_iam_member" "postgres_logs" {
  project = var.project_id
  role    = "roles/logging.logWriter"
  member  = google_service_account.postgres.member
}

# ---- passwords: generated at apply, never written to state ----

ephemeral "random_password" "admin" {
  length  = 32
  special = false
}

ephemeral "random_password" "database" {
  for_each = var.databases

  length  = 32
  special = false # alphanumeric: safe in a URL and in the role SQL on the VM
}

#trivy:ignore:GCP-0068 Google-managed encryption; a CMEK key is billed monthly.
resource "google_secret_manager_secret" "admin" {
  project   = var.project_id
  secret_id = local.admin_secret

  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret_version" "admin" {
  secret                 = google_secret_manager_secret.admin.id
  secret_data_wo         = ephemeral.random_password.admin.result
  secret_data_wo_version = var.password_version
}

# Each service reads its whole DSN from one secret; the VM reads the same
# secret to set that role's password, so there is a single source of truth.
#trivy:ignore:GCP-0068 Google-managed encryption; a CMEK key is billed monthly.
resource "google_secret_manager_secret" "database_url" {
  for_each = local.url_secrets

  project   = var.project_id
  secret_id = each.value

  replication {
    user_managed {
      replicas {
        location = var.region
      }
    }
  }
}

resource "google_secret_manager_secret_version" "database_url" {
  for_each = local.url_secrets

  secret                 = google_secret_manager_secret.database_url[each.key].id
  secret_data_wo         = "postgres://${each.key}:${ephemeral.random_password.database[each.key].result}@${google_compute_address.postgres.address}:5432/${each.key}?sslmode=disable"
  secret_data_wo_version = var.password_version
}

resource "google_secret_manager_secret_iam_member" "postgres_reads" {
  for_each = merge(
    { admin = google_secret_manager_secret.admin.id },
    { for d, s in google_secret_manager_secret.database_url : d => s.id },
  )

  project   = var.project_id
  secret_id = each.value
  role      = "roles/secretmanager.secretAccessor"
  member    = google_service_account.postgres.member
}

# ---- backups: nightly pg_dumpall, kept backup_retention_days ----

#trivy:ignore:GCP-0066 Google-managed encryption; a CMEK key is billed monthly.
#trivy:ignore:GCP-0078 Dumps are create-only and dated; versions would only add billed storage.
resource "google_storage_bucket" "backups" {
  project                     = var.project_id
  name                        = "${var.project_id}-${var.name}-pg-backups"
  location                    = upper(var.region)
  storage_class               = "STANDARD"
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"

  # Soft-deleted objects are billed as storage; retention already bounds the risk.
  soft_delete_policy {
    retention_duration_seconds = 0
  }

  lifecycle_rule {
    condition {
      age = var.backup_retention_days
    }
    action {
      type = "Delete"
    }
  }
}

# Create only: the VM can add dumps but not read, overwrite or delete them.
resource "google_storage_bucket_iam_member" "postgres_writes_backups" {
  bucket = google_storage_bucket.backups.name
  role   = "roles/storage.objectCreator"
  member = google_service_account.postgres.member
}

# ---- the VM ----

resource "google_compute_address" "postgres" {
  project      = var.project_id
  name         = "${var.name}-postgres"
  region       = var.region
  subnetwork   = var.subnetwork
  address_type = "INTERNAL"
}

#trivy:ignore:GCP-0034 Google-managed encryption; a CMEK key is billed monthly.
resource "google_compute_disk" "pgdata" {
  project = var.project_id
  name    = "${var.name}-pgdata"
  zone    = var.zone
  type    = "pd-standard"
  size    = var.data_disk_gb
}

data "google_compute_image" "cos" {
  project = "cos-cloud"
  family  = "cos-stable"
}

#trivy:ignore:GCP-0033 Google-managed encryption; a CMEK key is billed monthly.
resource "google_compute_instance" "postgres" {
  project                   = var.project_id
  name                      = "${var.name}-postgres"
  zone                      = var.zone
  machine_type              = "e2-micro"
  tags                      = ["postgres", "iap-ssh"]
  allow_stopping_for_update = true

  metadata = {
    enable-oslogin         = "TRUE"
    block-project-ssh-keys = "TRUE"
    google-logging-enabled = "true"
    # Secret NAMES only; values are fetched on the VM at every boot.
    user-data = templatefile("${path.module}/cloud-init.yaml.tftpl", {
      project      = var.project_id
      region       = var.region
      image        = var.postgres_image
      bucket       = google_storage_bucket.backups.name
      admin_secret = local.admin_secret
      url_secrets  = join(" ", [for d, s in local.url_secrets : "${d}:${s}"])
    })
  }

  boot_disk {
    auto_delete = true

    initialize_params {
      image = data.google_compute_image.cos.self_link
      size  = 10
      type  = "pd-standard"
    }
  }

  # A separate disk: the VM can be recreated without losing data.
  attached_disk {
    source      = google_compute_disk.pgdata.id
    device_name = "pgdata"
  }

  # No access_config: no public IP.
  network_interface {
    subnetwork = var.subnetwork
    network_ip = google_compute_address.postgres.address
  }

  scheduling {
    automatic_restart   = true
    on_host_maintenance = "MIGRATE"
    preemptible         = false
    provisioning_model  = "STANDARD"
  }

  service_account {
    email  = google_service_account.postgres.email
    scopes = ["cloud-platform"] # access is narrowed by IAM above
  }

  shielded_instance_config {
    enable_secure_boot          = true
    enable_vtpm                 = true
    enable_integrity_monitoring = true
  }

  lifecycle {
    # A new cos-stable image must not recreate the database host.
    ignore_changes = [boot_disk[0].initialize_params[0].image]
  }

  depends_on = [
    google_secret_manager_secret_iam_member.postgres_reads,
    google_secret_manager_secret_version.admin,
    google_secret_manager_secret_version.database_url,
  ]
}
