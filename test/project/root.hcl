locals {
  globals = read_terragrunt_config("${get_parent_terragrunt_dir()}/infrastructure/globals.hcl").locals
  backend = read_terragrunt_config("${get_parent_terragrunt_dir()}/backend.hcl").locals
  state   = "${path_relative_to_include()}/terraform.tfstate"

  backend_configs = {
    local = {
      path = "${get_parent_terragrunt_dir()}/.state/${local.state}"
    }
    s3 = {
      bucket                      = local.backend.s3_bucket
      key                         = local.state
      region                      = "us-east-1"
      endpoints                   = { s3 = local.backend.s3_endpoint }
      use_path_style              = true
      use_lockfile                = true
      skip_credentials_validation = true
      skip_metadata_api_check     = true
      skip_region_validation      = true
      skip_requesting_account_id  = true
    }
  }
}

remote_state {
  backend = local.backend.type
  config  = local.backend_configs[local.backend.type]

  generate = {
    path      = "backend.tf"
    if_exists = "overwrite_terragrunt"
  }
}

inputs = local.globals
