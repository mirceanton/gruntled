include "root" {
  path = find_in_parent_folders("root.hcl")
}

# No mock outputs on purpose: this unit can't be planned until app/web has been applied.
dependency "web" {
  config_path = "../app/web"
}

inputs = {
  target = dependency.web.outputs.hostname
}
