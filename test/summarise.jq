# Reduces a Terragrunt report and its plan JSON to {unit: {status, <non-zero counts>}}, using the statuses and counting
# rules in section 6 of docs/design.md. An unrecognised action stops the check with an error.
#
# Arguments: $units (from terragrunt find), $report, and $plans, an object of plan JSON by unit, or null for an apply.

def tally($name; condition): if condition then {($name): 1} else {} end;

def resource_counts:
  .change.actions as $actions
  | ({
      "create": ["create"], "update": ["update"], "delete": ["destroy"], "forget": ["forget"],
      "delete,create": ["replace"], "create,delete": ["replace"], "forget,create": ["forget", "create"],
      "no-op": [], "read": []
    }[$actions | join(",")] // error("unrecognised actions: \($actions)")) as $names
  | {($names[]): 1}, tally("import"; .change.importing), tally("move"; .previous_address);

def counts:
  reduce (
    (.resource_changes[]? | resource_counts),
    (.output_changes // {} | .[] | tally("output"; .actions != ["no-op"]))
    | to_entries[]
  ) as $item ({}; .[$item.key] += $item.value);

def planned($plan):
  if $plan == null or $plan.errored then {status: "unknown"}
  else ($plan | counts) as $counts
  | {status: (if $counts == {} then "no_changes" else "changes" end)} + $counts
  end;

($report | map({(.Name): .Result}) | add // {}) as $results
| ($units | map(select(.type != "stack").path)) + ($results | keys) | unique
| map({(.): (
    . as $unit
    | $results[$unit]
    | if . == "succeeded" then (if $plans then planned($plans[$unit]) else {status: "applied"} end)
      elif . == "failed" then {status: "failed"}
      elif . == "early exit" then {status: "blocked"}
      else {status: "unknown"}
      end
  )})
| add
