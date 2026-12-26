terraform {
  required_providers {
    random = {
      source  = "hashicorp/random"
      version = "3.9.1"
    }
  }
}

resource "random_password" "database" {
  length = 24
}

# Not a real secret. Tests search public output for this value, which must never appear there.
resource "terraform_data" "marker" {
  input = sensitive("FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH")
}

output "database_password" {
  value     = random_password.database.result
  sensitive = true
}

output "marker" {
  value     = terraform_data.marker.output
  sensitive = true
}
