variable "environment" {
  type = string
}

variable "target" {
  type = string
}

resource "terraform_data" "apex" {
  input = "${var.environment}.example.invalid -> ${var.target}"
}

resource "terraform_data" "www" {
  input = "www.${var.environment}.example.invalid -> ${var.target}"
}
