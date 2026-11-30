variable "backup_retention_days" {
  description = "Days a nightly pg_dumpall is kept in Cloud Storage"
  type        = number
  default     = 14

  validation {
    condition     = var.backup_retention_days >= 1 && var.backup_retention_days <= 60
    error_message = "backup_retention_days must be between 1 and 60."
  }
}

variable "data_disk_gb" {
  description = "Size of the Postgres data disk; with the 10 GB boot disk it must fit the 30 GB free tier"
  type        = number
  default     = 10

  validation {
    condition     = var.data_disk_gb >= 10 && var.data_disk_gb <= 20
    error_message = "data_disk_gb must be 10 to 20: boot (10) + data must stay within the 30 GB free standard disk."
  }
}

variable "databases" {
  description = "One database and role per service => the driver whose DSN format its secret uses (pgx or asyncpg)"
  type        = map(string)
  default = {
    auth      = "pgx"
    inventory = "pgx"
    orders    = "asyncpg"
    payments  = "asyncpg"
  }

  validation {
    condition     = alltrue([for d, _ in var.databases : can(regex("^[a-z][a-z0-9_]{1,30}$", d))])
    error_message = "Database names must be lowercase identifiers (they are used unquoted in SQL)."
  }

  validation {
    condition     = alltrue([for _, drv in var.databases : contains(["pgx", "asyncpg"], drv)])
    error_message = "Driver must be pgx or asyncpg."
  }
}

variable "name" {
  description = "Prefix for every resource name"
  type        = string
}

variable "password_version" {
  description = "Bump to rotate every Postgres password (the VM resyncs the roles on its next boot)"
  type        = string
  default     = "1"
}

variable "postgres_image" {
  description = "Postgres image, pulled through the Artifact Registry Docker Hub proxy"
  type        = string
}

variable "project_id" {
  description = "GCP project"
  type        = string
}

variable "region" {
  description = "Region; the e2-micro is free only in us-west1, us-central1 and us-east1"
  type        = string

  validation {
    condition     = contains(["us-west1", "us-central1", "us-east1"], var.region)
    error_message = "The free e2-micro exists only in us-west1, us-central1 and us-east1."
  }
}

variable "subnetwork" {
  description = "Subnet ID for the VM (Private Google Access on)"
  type        = string
}

variable "zone" {
  description = "Zone of the VM and its data disk"
  type        = string

  validation {
    condition     = startswith(var.zone, "${var.region}-")
    error_message = "zone must be in region."
  }
}
