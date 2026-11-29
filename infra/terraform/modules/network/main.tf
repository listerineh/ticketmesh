# One VPC, two subnets. Cost: $0. VPCs, subnets, firewall rules and Private
# Google Access are free; only traffic is billed, and Cloud Run to the VM stays
# inside one region.

locals {
  # Google's range for IAP TCP forwarding: SSH reaches the VM without a public IP.
  iap_range = "35.235.240.0/20"
}

resource "google_compute_network" "main" {
  project                 = var.project_id
  name                    = var.name
  auto_create_subnetworks = false
  routing_mode            = "REGIONAL"
}

# The Postgres VM. Private Google Access lets it reach Secret Manager, Cloud
# Storage and Artifact Registry with no external IP and no Cloud NAT.
#trivy:ignore:GCP-0029 VPC flow logs are billed per GB; off to stay at $0.
#trivy:ignore:GCP-0076 Same: subnet logging is flow logs.
resource "google_compute_subnetwork" "vms" {
  project                  = var.project_id
  name                     = "${var.name}-vms"
  region                   = var.region
  network                  = google_compute_network.main.id
  ip_cidr_range            = var.vms_cidr
  private_ip_google_access = true
}

# Cloud Run Direct VPC egress (no Serverless VPC Access connector, which is
# billed as VMs). Services send only private ranges here.
#trivy:ignore:GCP-0029 VPC flow logs are billed per GB; off to stay at $0.
#trivy:ignore:GCP-0076 Same: subnet logging is flow logs.
resource "google_compute_subnetwork" "run" {
  project                  = var.project_id
  name                     = "${var.name}-run"
  region                   = var.region
  network                  = google_compute_network.main.id
  ip_cidr_range            = var.run_cidr
  private_ip_google_access = true
}

# Ingress is denied by default; these are the only two openings.
resource "google_compute_firewall" "postgres_from_run" {
  project       = var.project_id
  name          = "${var.name}-allow-postgres-from-run"
  network       = google_compute_network.main.id
  direction     = "INGRESS"
  source_ranges = [var.run_cidr]
  target_tags   = ["postgres"]

  allow {
    protocol = "tcp"
    ports    = ["5432"]
  }
}

resource "google_compute_firewall" "ssh_from_iap" {
  project       = var.project_id
  name          = "${var.name}-allow-ssh-from-iap"
  network       = google_compute_network.main.id
  direction     = "INGRESS"
  source_ranges = [local.iap_range]
  target_tags   = ["iap-ssh"]

  allow {
    protocol = "tcp"
    ports    = ["22"]
  }
}
