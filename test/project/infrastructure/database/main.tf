terraform {
  required_providers {
    random = {
      source  = "hashicorp/random"
      version = "3.9.1"
    }
  }
}

variable "environment" {
  type = string
}

variable "network_name" {
  type = string
}

variable "network_cidr" {
  type = string
}

variable "password" {
  type      = string
  sensitive = true
}

resource "random_id" "suffix" {
  byte_length = 4
}

resource "terraform_data" "database" {
  input = {
    environment  = var.environment
    network_name = var.network_name
    network_cidr = var.network_cidr
    password     = var.password
    size         = "small"
  }
}

output "host" {
  value = "database-${random_id.suffix.hex}.example.invalid"
}
