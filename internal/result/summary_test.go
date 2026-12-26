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
  "tools": {
    "terragrunt": "1.2.0",
    "opentofu": "1.13.2"
  },
  "units": [
    {
      "name": "app/api",
      "status": "changes",
      "counts": {
        "create": 1,
        "update": 2,
        "destroy": 3
      }
    },
    {
      "name": "network",
      "status": "failed"
    }
  ]
}`
	summary := Summarise("20261226T140312Z-plan", "plan", "c15c54e", terragrunt.Versions{Terragrunt: "1.2.0", OpenTofu: "1.13.2"}, []Unit{
		{Name: "app/api", Status: Changes, Counts: Counts{Create: 1, Update: 2, Destroy: 3}},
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

func TestSummaryResult(t *testing.T) {
	for _, test := range []struct {
		status Status
		want   Completion
	}{
		{NoChanges, Complete},
		{Changes, Complete},
		{Failed, Incomplete},
		{Blocked, Incomplete},
		{Unknown, Incomplete},
	} {
		units := []Unit{{Name: "a", Status: NoChanges}, {Name: "b", Status: test.status}, {Name: "c", Status: Changes}}
		if got := Summarise("", "", "", terragrunt.Versions{}, units).Result; got != test.want {
			t.Errorf("with a unit that is %s: got %s, want %s", test.status, got, test.want)
		}
	}
}
