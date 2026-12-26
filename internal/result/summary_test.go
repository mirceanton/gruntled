package result

import (
	"encoding/json"
	"testing"

	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// The expected text is the format in section 6 of docs/design.md. A new field must be safe to publish.
func TestSummaryFormat(t *testing.T) {
	const want = `{
  "schema": 1,
  "run_id": "20261226T140312Z-plan",
  "kind": "plan",
  "commit": "c15c54e",
  "result": "incomplete",
  "risk": "high",
  "tools": {
    "terragrunt": "1.2.0",
    "opentofu": "1.13.2"
  },
  "units": [
    {
      "name": "app/api",
      "status": "changes",
      "provisional": true,
      "counts": {
        "create": 1,
        "update": 2,
        "replace": 3,
        "destroy": 4,
        "import": 5,
        "forget": 6,
        "move": 7,
        "output": 8
      }
    },
    {
      "name": "network",
      "status": "failed",
      "provisional": false
    }
  ]
}`
	summary := Summarise("20261226T140312Z-plan", KindPlan, 0, "c15c54e", terragrunt.Versions{Terragrunt: "1.2.0", OpenTofu: "1.13.2"}, []Unit{
		{
			Name: "app/api", Status: Changes, Provisional: true,
			Counts: Counts{Create: 1, Update: 2, Replace: 3, Destroy: 4, Import: 5, Forget: 6, Move: 7, Output: 8},
		},
		{Name: "network", Status: Failed},
	})
	got, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A run without units, such as one with a merge conflict, must never look harmless.
func TestSummaryWithoutUnits(t *testing.T) {
	summary := Summarise("20261226T140312Z-plan-pr189", KindPlan, 189, "c15c54e", terragrunt.Versions{}, nil)
	if summary.Result != Incomplete || summary.Risk != High || summary.PR != 189 {
		t.Errorf("got %+v", summary)
	}
}

func TestSummaryResult(t *testing.T) {
	for _, test := range []struct {
		name        string
		statuses    []Status
		plan, drift Completion
	}{
		{"no changes", []Status{NoChanges, NoChanges}, Complete, Clean},
		{"changes", []Status{NoChanges, Changes, NoChanges}, Complete, Drifted},
		{"failed", []Status{NoChanges, Failed, NoChanges}, Incomplete, Incomplete},
		{"blocked", []Status{NoChanges, Blocked, NoChanges}, Incomplete, Incomplete},
		{"unknown", []Status{NoChanges, Unknown, NoChanges}, Incomplete, Incomplete},
		{"unrecognised", []Status{NoChanges, "new", NoChanges}, Incomplete, Incomplete},
		{"failed after changes", []Status{Changes, Failed}, Incomplete, Incomplete},
		{"blocked after changes", []Status{Changes, Blocked}, Incomplete, Incomplete},
		{"unknown after changes", []Status{Changes, Unknown}, Incomplete, Incomplete},
		{"changes after unknown", []Status{Unknown, Changes}, Incomplete, Incomplete},
		{"no units", nil, Incomplete, Incomplete},
	} {
		t.Run(test.name, func(t *testing.T) {
			var units []Unit
			for _, status := range test.statuses {
				units = append(units, Unit{Name: "unit", Status: status})
			}
			for kind, want := range map[Kind]Completion{KindPlan: test.plan, KindDrift: test.drift} {
				if got := Summarise("", kind, 0, "", terragrunt.Versions{}, units).Result; got != want {
					t.Errorf("%s: got %s, want %s", kind, got, want)
				}
			}
		})
	}
}
