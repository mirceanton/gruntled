package result

import (
	"slices"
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
		{"changed output", "succeeded", `{"format_version": "1.2", "output_changes": {"a": {"actions": ["update"]}, "b": {"actions": ["create"]}, "c": {"actions": ["no-op"]}}}`,
			Unit{Status: Changes, Counts: Counts{Output: 2}}},
		{"replace, delete first", "succeeded", resources(`["delete", "create"]`), Unit{Status: Changes, Counts: Counts{Replace: 1}}},
		{"replace, create first", "succeeded", resources(`["create", "delete"]`), Unit{Status: Changes, Counts: Counts{Replace: 1}}},
		{"forget", "succeeded", resources(`["forget"]`), Unit{Status: Changes, Counts: Counts{Forget: 1}}},
		{"forget, then create", "succeeded", resources(`["forget", "create"]`), Unit{Status: Changes, Counts: Counts{Create: 1, Forget: 1}}},
		{"import", "succeeded", `{"format_version": "1.2", "resource_changes": [{"change": {"actions": ["no-op"], "importing": {"id": "a"}}}]}`,
			Unit{Status: Changes, Counts: Counts{Import: 1}}},
		{"import with an unknown ID", "succeeded", `{"format_version": "1.2", "resource_changes": [{"change": {"actions": ["no-op"], "importing": {}}}]}`,
			Unit{Status: Changes, Counts: Counts{Import: 1}}},
		{"move", "succeeded", `{"format_version": "1.2", "resource_changes": [{"previous_address": "a.b", "change": {"actions": ["no-op"]}}]}`,
			Unit{Status: Changes, Counts: Counts{Move: 1}}},
		{"import, move and update of one resource", "succeeded",
			`{"format_version": "1.2", "resource_changes": [{"previous_address": "a.b", "change": {"actions": ["update"], "importing": {"id": "a"}}}]}`,
			Unit{Status: Changes, Counts: Counts{Update: 1, Import: 1, Move: 1}}},

		{"failed", "failed", "", Unit{Status: Failed}},
		{"failed with a plan", "failed", unchanged, Unit{Status: Failed}},
		{"early exit", "early exit", "", Unit{Status: Blocked}},
		{"missing from the report", "", unchanged, Unit{Status: Unknown}},
		{"unrecognised result", "excluded", unchanged, Unit{Status: Unknown}},
		{"no plan", "succeeded", "", Unit{Status: Unknown}},

		{"unrecognised action", "succeeded", resources(`["create"]`, `["explode"]`), Unit{Status: Unknown}},
		{"no action", "succeeded", resources(`[]`), Unit{Status: Unknown}},
		{"unrecognised pair of actions", "succeeded", resources(`["create", "forget"]`), Unit{Status: Unknown}},
		{"import with an unrecognised action", "succeeded",
			`{"format_version": "1.2", "resource_changes": [{"change": {"actions": ["explode"], "importing": {"id": "a"}}}]}`,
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

func TestProvisional(t *testing.T) {
	unit := func(name, action string, dependencies ...string) terragrunt.Unit {
		plan, err := terragrunt.ParsePlan([]byte(resources(`["` + action + `"]`)))
		if err != nil {
			t.Fatal(err)
		}
		return terragrunt.Unit{Name: name, Result: terragrunt.Succeeded, Plan: plan, Dependencies: dependencies}
	}
	for _, test := range []struct {
		name  string
		units []terragrunt.Unit
		want  []string
	}{
		{"both change", []terragrunt.Unit{unit("a", "create"), unit("b", "create", "a")}, []string{"b"}},
		{"only the dependency changes", []terragrunt.Unit{unit("a", "create"), unit("b", "no-op", "a")}, []string{"b"}},
		{"only the dependent changes", []terragrunt.Unit{unit("a", "no-op"), unit("b", "create", "a")}, nil},
		{"second dependency changes", []terragrunt.Unit{unit("a", "no-op"), unit("b", "create"), unit("c", "no-op", "a", "b")}, []string{"c"}},
		{"listed before its dependency", []terragrunt.Unit{unit("a", "create", "b"), unit("b", "create")}, []string{"a"}},
		{"through an unchanged unit", []terragrunt.Unit{unit("a", "create"), unit("b", "no-op", "a"), unit("c", "create", "b")}, []string{"b", "c"}},
		{"unrelated", []terragrunt.Unit{unit("a", "create"), unit("b", "create")}, nil},
		{"dependency outside the run", []terragrunt.Unit{unit("a", "create", "../outside")}, nil},
		{"cycle", []terragrunt.Unit{unit("a", "no-op", "b"), unit("b", "no-op", "a")}, nil},
		{"blocked by a changed unit", []terragrunt.Unit{unit("a", "create"),
			{Name: "b", Result: terragrunt.EarlyExit, Dependencies: []string{"a"}}}, []string{"b"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var got []string
			for _, unit := range Classify(test.units) {
				if unit.Provisional {
					got = append(got, unit.Name)
				}
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("got %v, want %v", got, test.want)
			}
		})
	}
}

// The plan must never make an apply look better than it was.
func TestClassifyApply(t *testing.T) {
	plan, err := terragrunt.ParsePlan([]byte(resources(`["update"]`)))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		planned bool
		applied terragrunt.Result
		want    Status
		risk    Risk
	}{
		{"applied", true, terragrunt.Succeeded, Applied, Medium},
		{"applied without a plan", false, terragrunt.Succeeded, Applied, High},
		{"failed", true, terragrunt.Failed, Failed, High},
		{"blocked", true, terragrunt.EarlyExit, Blocked, High},
		{"nothing known about the apply", true, "", Unknown, High},
		{"unrecognised result", true, "excluded", Unknown, High},
		{"nothing known at all", false, "", Unknown, High},
	} {
		t.Run(test.name, func(t *testing.T) {
			unit := terragrunt.Unit{Name: "unit", Result: terragrunt.Failed, Applied: test.applied}
			if test.planned {
				unit.Result, unit.Plan = terragrunt.Succeeded, plan
			}
			units := ClassifyApply([]terragrunt.Unit{unit})
			if units[0].Status != test.want || RunRisk(units) != test.risk {
				t.Errorf("got %s with %s risk, want %s with %s", units[0].Status, RunRisk(units), test.want, test.risk)
			}
			summary := Summarise("", KindApply, 0, "", terragrunt.Versions{}, units)
			if complete := summary.Result == Complete; complete != (test.want == Applied) {
				t.Errorf("got result %s", summary.Result)
			}
			public := summary.Units[0]
			if public.Counts != nil || (public.PlannedCounts != nil) != test.planned || test.planned && public.PlannedCounts.Update != 1 {
				t.Errorf("got counts %v and planned counts %v", public.Counts, public.PlannedCounts)
			}
		})
	}
}
