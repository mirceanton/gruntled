terraform {
  required_providers {
    random = {
      source  = "hashicorp/random"
      version = "3.9.1"
    }
  }
}

resource "random_pet" "name" {}

resource "random_integer" "subnet" {
  min = 0
  max = 255
}

output "name" {
  value = random_pet.name.id
}

output "cidr" {
  value = "10.0.${random_integer.subnet.result}.0/24"
}
