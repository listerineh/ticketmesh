# ticketmesh on GCP (ADR 0009). This step: the network and Postgres. Cloud Run
# services, Pub/Sub, Scheduler and Firestore come next.

locals {
  name = "ticketmesh"

  apis = toset([
    "artifactregistry.googleapis.com",
    "compute.googleapis.com",
    "iam.googleapis.com",
    "logging.googleapis.com",
    "secretmanager.googleapis.com",
    "storage.googleapis.com",
  ])
}

resource "google_project_service" "api" {
  for_each = local.apis

  project            = var.project_id
  service            = each.value
  disable_on_destroy = false
}

# Docker Hub through Artifact Registry: the VM pulls over Private Google Access,
# so it needs neither a public IP nor Cloud NAT (about $1/month plus traffic).
# Cost: $0 while cached images stay under the 0.5 GB free storage.
resource "google_artifact_registry_repository" "dockerhub" {
  project       = var.project_id
  location      = var.region
  repository_id = "dockerhub"
  format        = "DOCKER"
  mode          = "REMOTE_REPOSITORY"
  description   = "Docker Hub proxy"

  remote_repository_config {
    description = "Docker Hub"

    docker_repository {
      public_repository = "DOCKER_HUB"
    }
  }

  # Stay under the free 0.5 GB: drop cache entries after 30 days (re-pulled on demand).
  cleanup_policy_dry_run = false
  cleanup_policies {
    id     = "expire-cache"
    action = "DELETE"

    condition {
      older_than = "2592000s"
    }
  }

  depends_on = [google_project_service.api]
}

module "network" {
  source = "../modules/network"

  name       = local.name
  project_id = var.project_id
  region     = var.region

  depends_on = [google_project_service.api]
}

module "data" {
  source = "../modules/data"

  name             = local.name
  project_id       = var.project_id
  region           = var.region
  zone             = var.zone
  subnetwork       = module.network.vms_subnet_id
  password_version = var.password_version
  postgres_image   = "${var.region}-docker.pkg.dev/${var.project_id}/${google_artifact_registry_repository.dockerhub.repository_id}/library/postgres:${var.postgres_tag}"

  depends_on = [google_project_service.api]
}

resource "google_artifact_registry_repository_iam_member" "postgres_pulls" {
  project    = var.project_id
  location   = google_artifact_registry_repository.dockerhub.location
  repository = google_artifact_registry_repository.dockerhub.name
  role       = "roles/artifactregistry.reader"
  member     = "serviceAccount:${module.data.postgres_service_account}"
}
