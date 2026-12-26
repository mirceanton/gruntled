package result

import (
	"testing"

	"github.com/mirceanton/gruntled/internal/terragrunt"
)

func TestClassify(t *testing.T) {
	const unchanged = `{"format_version": "1.2"}`
	for _, test := range []struct {
		name         string
		reportResult terragrunt.Result
		plan         string
		want         Unit
	}{
		{"no changes", "succeeded", unchanged, Unit{Status: NoChanges}},
		{"no-op and read", "succeeded", resources(`["no-op"]`, `["read"]`), Unit{Status: NoChanges}},
		{"unchanged output", "succeeded", `{"format_version": "1.2", "output_changes": {"a": {"actions": ["no-op"]}}}`, Unit{Status: NoChanges}},
		{"create", "succeeded", resources(`["create"]`), Unit{Status: Changes, Counts: Counts{Create: 1}}},
		{"update", "succeeded", resources(`["update"]`), Unit{Status: Changes, Counts: Counts{Update: 1}}},
		{"destroy", "succeeded", resources(`["delete"]`), Unit{Status: Changes, Counts: Counts{Destroy: 1}}},
		{"several", "succeeded", resources(`["create"]`, `["update"]`, `["create"]`, `["no-op"]`),
			Unit{Status: Changes, Counts: Counts{Create: 2, Update: 1}}},
		{"changed output", "succeeded", `{"format_version": "1.2", "output_changes": {"a": {"actions": ["update"]}}}`, Unit{Status: Changes}},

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
		{"import", "succeeded", `{"format_version": "1.2", "resource_changes": [{"change": {"actions": ["no-op"], "importing": {"id": "a"}}}]}`,
			Unit{Status: Unknown}},
		{"move", "succeeded", `{"format_version": "1.2", "resource_changes": [{"previous_address": "a.b", "change": {"actions": ["no-op"]}}]}`,
			Unit{Status: Unknown}},
	} {
		t.Run(test.name, func(t *testing.T) {
			unit := terragrunt.Unit{Name: "unit", Result: test.reportResult}
			if test.plan != "" {
				var err error
				if unit.Plan, err = terragrunt.ParsePlan([]byte(test.plan)); err != nil {
					t.Fatal(err)
				}
			}
			test.want.Name = "unit"
			if got := Classify([]terragrunt.Unit{unit}); len(got) != 1 || got[0] != test.want {
				t.Errorf("got %+v, want %+v", got, test.want)
			}
		})
	}
}

// resources returns plan JSON with one resource for each list of actions.
func resources(actions ...string) string {
	plan := `{"format_version": "1.2", "resource_changes": [`
	for i, a := range actions {
		if i > 0 {
			plan += ","
		}
		plan += `{"change": {"actions": ` + a + `}}`
	}
	return plan + `]}`
}
