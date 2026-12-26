variable "name" {
  type = string
}

variable "environment" {
  type = string
}

variable "database_host" {
  type = string
}

resource "terraform_data" "app" {
  input = {
    name          = var.name
    environment   = var.environment
    database_host = var.database_host
    port          = 8080
  }
}

output "hostname" {
  value = "${var.name}.example.invalid"
}
