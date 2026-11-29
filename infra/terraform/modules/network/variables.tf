variable "name" {
  description = "Prefix for every resource name"
  type        = string
}

variable "project_id" {
  description = "GCP project that owns the network"
  type        = string
}

variable "region" {
  description = "Region of both subnets"
  type        = string
}

variable "run_cidr" {
  description = "Subnet that Cloud Run Direct VPC egress takes addresses from (two per instance)"
  type        = string
  default     = "10.10.1.0/26"

  validation {
    condition     = can(cidrhost(var.run_cidr, 0)) && tonumber(split("/", var.run_cidr)[1]) <= 26
    error_message = "run_cidr must be a valid CIDR of /26 or larger: Direct VPC egress needs room for scale-out."
  }
}

variable "vms_cidr" {
  description = "Subnet of the Postgres VM"
  type        = string
  default     = "10.10.0.0/28"

  validation {
    condition     = can(cidrhost(var.vms_cidr, 0))
    error_message = "vms_cidr must be a valid CIDR."
  }
}
