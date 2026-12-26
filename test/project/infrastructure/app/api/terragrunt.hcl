include "root" {
  path = find_in_parent_folders("root.hcl")
}

terraform {
  source = "${dirname(find_in_parent_folders("root.hcl"))}/modules//app"
}

dependency "database" {
  config_path = "../../database"

  mock_outputs = {
    host = "mock-database.example.invalid"
  }
  mock_outputs_allowed_terraform_commands = ["init", "validate", "plan"]
}

inputs = {
  name          = "api"
  database_host = dependency.database.outputs.host
}
