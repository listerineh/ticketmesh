# Run once, with local state, to create the bucket that holds the real state.
# Cost: $0 (a few KB of state inside the 5 GB-month free Cloud Storage tier).

terraform {
  required_version = ">= 1.11"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 8.11.0"
    }
  }
}

variable "project_id" {
  description = "GCP project"
  type        = string
}

variable "region" {
  description = "Bucket region; one of the Cloud Storage free-tier regions"
  type        = string
  default     = "us-central1"

  validation {
    condition     = contains(["us-west1", "us-central1", "us-east1"], var.region)
    error_message = "Free Cloud Storage exists only in us-west1, us-central1 and us-east1."
  }
}

provider "google" {
  project = var.project_id
  region  = var.region
}

# Locking is native to the gcs backend; versioning lets a bad write be undone.
#trivy:ignore:GCP-0066 Google-managed encryption; a CMEK key is billed monthly.
resource "google_storage_bucket" "state" {
  name                        = "${var.project_id}-tfstate"
  location                    = upper(var.region)
  storage_class               = "STANDARD"
  uniform_bucket_level_access = true
  public_access_prevention    = "enforced"

  versioning {
    enabled = true
  }

  lifecycle_rule {
    condition {
      num_newer_versions = 10
      with_state         = "ARCHIVED"
    }
    action {
      type = "Delete"
    }
  }

  lifecycle {
    prevent_destroy = true
  }
}

output "state_bucket" {
  description = "Pass to: terraform init -backend-config=bucket=<this>"
  value       = google_storage_bucket.state.name
}
