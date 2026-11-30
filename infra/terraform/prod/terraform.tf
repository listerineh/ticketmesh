terraform {
  required_version = ">= 1.11"

  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "~> 8.11.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.7"
    }
    tls = {
      source  = "hashicorp/tls"
      version = "~> 4.1" # ephemeral tls_private_key
    }
  }

  # The bucket comes from ../bootstrap:
  #   terraform init -backend-config=bucket=<project>-tfstate
  backend "gcs" {
    prefix = "ticketmesh/prod"
  }
}
