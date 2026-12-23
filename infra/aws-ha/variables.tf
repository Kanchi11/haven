variable "region" {
  type    = string
  default = "us-east-2"
}

variable "release_bucket" {
  description = "The bucket CI uploads releases to (the single-machine stack's output release_bucket)."
  type        = string
}

variable "release_sha" {
  description = "The release to run: a commit SHA with releases/<sha>.tar.gz in the bucket."
  type        = string
  validation {
    condition     = can(regex("^[0-9a-f]{7,40}$", var.release_sha))
    error_message = "A git commit SHA."
  }
}

variable "instance_type" {
  type    = string
  default = "t4g.small"
}

variable "instances" {
  description = "Machines in the group: each runs a control plane (one leads), a router and an agent."
  type        = number
  default     = 2
  validation {
    condition     = var.instances >= 1 && var.instances <= 6
    error_message = "Between 1 and 6."
  }
}

variable "db_instance_class" {
  type    = string
  default = "db.t4g.micro"
}

variable "domain" {
  description = "Apps are served at <app>.<domain>; point a wildcard DNS record at the load balancer."
  type        = string
}
