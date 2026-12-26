package terragrunt

import "testing"

func TestParsePlan(t *testing.T) {
	for _, test := range []struct {
		name  string
		data  string
		valid bool
	}{
		{"complete", `{"format_version": "1.2", "errored": false}`, true},
		{"errored", `{"format_version": "1.2", "errored": true}`, false},
		{"not a plan", `{}`, false},
		{"cut short", `{"format_version": "1.2"`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			plan, err := ParsePlan([]byte(test.data))
			if valid := err == nil && plan != nil; valid != test.valid {
				t.Errorf("got plan %v and error %v, want valid: %t", plan, err, test.valid)
			}
		})
	}
}
