// Package result turns what Terragrunt reported into a status and change counts for each unit.
package result

import (
	"strings"

	"github.com/mirceanton/gruntled/internal/terragrunt"
)

// Status is a unit's status, as defined in section 6 of docs/design.md.
type Status string

const (
	NoChanges Status = "no_changes"
	Changes   Status = "changes"
	Failed    Status = "failed"
	Blocked   Status = "blocked"
	Unknown   Status = "unknown"
)

// Planned reports whether the unit was planned successfully.
func (s Status) Planned() bool {
	return s == NoChanges || s == Changes
}

// Counts holds the number of resources with each kind of change.
type Counts struct {
	Create  int `json:"create"`
	Update  int `json:"update"`
	Destroy int `json:"destroy"`
}

// Unit is the result of one unit. Counts are only meaningful when Status is planned.
type Unit struct {
	Name   string
	Status Status
	Counts Counts
}

// Classify returns the result of each unit, in the same order.
func Classify(planned []terragrunt.Unit) []Unit {
	units := make([]Unit, len(planned))
	for i, p := range planned {
		unit := Unit{Name: p.Name, Status: Unknown}
		switch p.Result {
		case terragrunt.Succeeded:
			if p.Plan != nil {
				unit.Status, unit.Counts = count(p.Plan)
			}
		case terragrunt.Failed:
			unit.Status = Failed
		case terragrunt.EarlyExit:
			unit.Status = Blocked
		}
		units[i] = unit
	}
	return units
}

// count counts the changes in a plan. A change it can't count makes the unit unknown.
func count(plan *terragrunt.Plan) (Status, Counts) {
	status := NoChanges
	var counts Counts
	for _, resource := range plan.ResourceChanges {
		// Imports and moves have the action no-op.
		if resource.Change.Importing != nil || resource.PreviousAddress != "" {
			return Unknown, Counts{}
		}
		switch strings.Join(resource.Change.Actions, ",") {
		case "no-op", "read":
			continue
		case "create":
			counts.Create++
		case "update":
			counts.Update++
		case "delete":
			counts.Destroy++
		default:
			return Unknown, Counts{}
		}
		status = Changes
	}
	for _, output := range plan.OutputChanges {
		if strings.Join(output.Actions, ",") != "no-op" {
			status = Changes
		}
	}
	return status, counts
}
