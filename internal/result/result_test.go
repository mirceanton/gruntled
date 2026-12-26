package result

import (
	"encoding/json"
	"testing"

	"github.com/mirceanton/gruntled/internal/terragrunt"
)

func TestClassify(t *testing.T) {
	const unchanged = `{"format_version": "1.2"}`
	for _, test := range []struct {
		name         string
		reportResult string
		plan         string
		want         Unit
	}{
		{"no changes", "succeeded", unchanged, Unit{Status: NoChanges}},
		{"no-op and read", "succeeded", resources(`["no-op"]`, `["read"]`), Unit{Status: NoChanges}},
		{"unchanged output", "succeeded", `{"output_changes": {"a": {"actions": ["no-op"]}}}`, Unit{Status: NoChanges}},
		{"create", "succeeded", resources(`["create"]`), Unit{Status: Changes, Counts: Counts{Create: 1}}},
		{"update", "succeeded", resources(`["update"]`), Unit{Status: Changes, Counts: Counts{Update: 1}}},
		{"destroy", "succeeded", resources(`["delete"]`), Unit{Status: Changes, Counts: Counts{Destroy: 1}}},
		{"several", "succeeded", resources(`["create"]`, `["update"]`, `["create"]`, `["no-op"]`),
			Unit{Status: Changes, Counts: Counts{Create: 2, Update: 1}}},
		{"changed output", "succeeded", `{"output_changes": {"a": {"actions": ["update"]}}}`, Unit{Status: Changes}},

		{"failed", "failed", "", Unit{Status: Failed}},
		{"failed with a plan", "failed", unchanged, Unit{Status: Failed}},
		{"early exit", "early exit", "", Unit{Status: Blocked}},
		{"missing from the report", "", unchanged, Unit{Status: Unknown}},
		{"unrecognised result", "excluded", unchanged, Unit{Status: Unknown}},
		{"no plan", "succeeded", "", Unit{Status: Unknown}},

		{"unrecognised action", "succeeded", resources(`["create"]`, `["explode"]`), Unit{Status: Unknown}},
		{"no action", "succeeded", resources(`[]`), Unit{Status: Unknown}},
		// Not counted yet, so they must not look like a unit without changes.
		{"replace", "succeeded", resources(`["delete", "create"]`), Unit{Status: Unknown}},
		{"replace, create first", "succeeded", resources(`["create", "delete"]`), Unit{Status: Unknown}},
		{"forget", "succeeded", resources(`["forget"]`), Unit{Status: Unknown}},
		{"import", "succeeded", `{"resource_changes": [{"change": {"actions": ["no-op"], "importing": {"id": "a"}}}]}`,
			Unit{Status: Unknown}},
		{"move", "succeeded", `{"resource_changes": [{"previous_address": "a.b", "change": {"actions": ["no-op"]}}]}`,
			Unit{Status: Unknown}},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := terragrunt.Run{Units: []string{"unit"}, Results: map[string]string{}, Plans: map[string]terragrunt.Plan{}}
			if test.reportResult != "" {
				run.Results["unit"] = test.reportResult
			}
			if test.plan != "" {
				var plan terragrunt.Plan
				if err := json.Unmarshal([]byte(test.plan), &plan); err != nil {
					t.Fatal(err)
				}
				run.Plans["unit"] = plan
			}
			test.want.Name = "unit"
			if got := Classify(run); len(got) != 1 || got[0] != test.want {
				t.Errorf("got %+v, want %+v", got, test.want)
			}
		})
	}
}

// resources returns plan JSON with one resource for each list of actions.
func resources(actions ...string) string {
	plan := `{"resource_changes": [`
	for i, a := range actions {
		if i > 0 {
			plan += ","
		}
		plan += `{"change": {"actions": ` + a + `}}`
	}
	return plan + `]}`
}
