variable "command" {
  description = "Entrypoint override of the app container (one image can hold several binaries)"
  type        = list(string)
  default     = null
}

variable "concurrency" {
  description = "Requests one instance serves at once"
  type        = number
  default     = 80
}

variable "env" {
  description = "Plain environment variables of the app container"
  type        = map(string)
  default     = {}
}

variable "health_path" {
  description = "HTTP path the app answers once it can serve (startup probe)"
  type        = string
  default     = "/healthz"
}

variable "image" {
  description = "Image of the app container"
  type        = string
}

variable "max_instances" {
  description = "Upper bound on instances; scale-out is the only way the bill grows"
  type        = number
  default     = 2

  validation {
    condition     = var.max_instances >= 1 && var.max_instances <= 10
    error_message = "max_instances must be 1 to 10."
  }
}

variable "memory" {
  description = "Memory of the app container"
  type        = string
  default     = "512Mi"
}

variable "name" {
  description = "Service name (also the service account ID)"
  type        = string

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{5,29}$", var.name))
    error_message = "name must be 6 to 30 lowercase letters, digits or hyphens (a service account ID)."
  }
}

variable "port" {
  description = "Port of the app; on loopback behind the sidecar, or the ingress port when there is none"
  type        = number
}

variable "project_id" {
  description = "GCP project"
  type        = string
}

variable "public" {
  description = "Accept traffic from the internet (only the gateway); otherwise internal only"
  type        = bool
  default     = false
}

variable "region" {
  description = "Cloud Run region"
  type        = string
}

variable "secret_env" {
  description = "Environment variables read from Secret Manager: name => secret ID (latest version)"
  type        = map(string)
  default     = {}
}

variable "secret_file" {
  description = "One secret mounted as a file in the app container: <mount_path>/<file> (a Cloud Run secret volume holds one secret)"
  type = object({
    mount_path = string
    file       = string
    secret     = string
  })
  default = null
}

variable "sidecar" {
  description = "The auth sidecar in front of the app; null when the app is the ingress itself"
  type = object({
    image   = string
    command = optional(list(string))
    env     = optional(map(string), {})
    # Cloud Run's single port speaks HTTP/1.1 and h2c (gRPC) when true.
    http2 = optional(bool, false)
  })
  default = null
}

variable "subnetwork" {
  description = "Subnet ID for Direct VPC egress"
  type        = string
}

variable "timeout_seconds" {
  description = "Request timeout; WebSockets live at most this long"
  type        = number
  default     = 60

  validation {
    condition     = var.timeout_seconds >= 1 && var.timeout_seconds <= 3600
    error_message = "Cloud Run allows a request timeout of 1 to 3600 seconds."
  }
}
