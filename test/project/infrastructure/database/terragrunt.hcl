include "root" {
  path = find_in_parent_folders("root.hcl")
}

dependency "network" {
  config_path = "../network"

  mock_outputs = {
    name = "mock-network"
    cidr = "192.0.2.0/24"
  }
  mock_outputs_allowed_terraform_commands = ["init", "validate", "plan"]
}

dependency "secrets" {
  config_path = "../secrets"

  mock_outputs = {
    database_password = "mock-password"
  }
  mock_outputs_allowed_terraform_commands = ["init", "validate", "plan"]
}

inputs = {
  network_name = dependency.network.outputs.name
  network_cidr = dependency.network.outputs.cidr
  password     = dependency.secrets.outputs.database_password
}
