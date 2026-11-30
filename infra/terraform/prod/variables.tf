variable "image_tag" {
  description = "Tag of every service image in the registry (the commit SHA CI pushed)"
  type        = string

  validation {
    condition     = can(regex("^[A-Za-z0-9_.-]{1,128}$", var.image_tag))
    error_message = "image_tag must be a valid Docker tag."
  }
}

variable "password_version" {
  description = "Bump to rotate every Postgres password"
  type        = string
  default     = "1"
}

variable "postgres_tag" {
  description = "Docker Hub tag of the Postgres image (same as docker-compose.yml)"
  type        = string
  default     = "17.6-alpine"
}

variable "project_id" {
  description = "GCP project"
  type        = string
}

variable "region" {
  description = "Region for everything; a free-tier region"
  type        = string
  default     = "us-central1"
}

variable "zone" {
  description = "Zone of the Postgres VM"
  type        = string
  default     = "us-central1-a"
}
