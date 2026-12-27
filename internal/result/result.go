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
	Applied   Status = "applied"
	Failed    Status = "failed"
	Blocked   Status = "blocked"
	Unknown   Status = "unknown"
)

// Planned reports whether the unit was planned successfully.
func (s Status) Planned() bool {
	return s == NoChanges || s == Changes
}

// Counts holds the number of changes of each kind. A resource that is imported or moved can also count as another kind.
type Counts struct {
	Create  int `json:"create"`
	Update  int `json:"update"`
	Replace int `json:"replace"`
	Destroy int `json:"destroy"`
	Import  int `json:"import"`
	Forget  int `json:"forget"`
	Move    int `json:"move"`
	Output  int `json:"output"`
}

// Unit is the result of one unit. Counts are only meaningful if it was planned.
type Unit struct {
	Name   string
	Status Status
	Counts Counts
	// BeforeApply is the unit's status in the plan before an apply. It is empty in other runs.
	BeforeApply Status
	// Provisional means that a unit this one depends on, directly or not, has changes in the same plan. This unit's real
	// changes may differ once those are applied, even if it has none now.
	Provisional bool
}

// planned reports whether the unit was planned successfully, which says nothing about its apply.
func (u Unit) planned() bool {
	return u.Status.Planned() || u.BeforeApply.Planned()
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
	markProvisional(units, planned)
	return units
}

// ClassifyApply returns the result of each unit of an apply, in the same order. The status comes only from the apply, and
// everything else from the plan before it.
func ClassifyApply(applied []terragrunt.Unit) []Unit {
	units := Classify(applied)
	for i, a := range applied {
		units[i].BeforeApply, units[i].Status = units[i].Status, Unknown
		switch a.Applied {
		case terragrunt.Succeeded:
			units[i].Status = Applied
		case terragrunt.Failed:
			units[i].Status = Failed
		case terragrunt.EarlyExit:
			units[i].Status = Blocked
		}
	}
	return units
}

// markProvisional marks every unit that depends on a changed one. planned holds the same units in the same order.
func markProvisional(units []Unit, planned []terragrunt.Unit) {
	dependents := make(map[string][]int)
	for i, p := range planned {
		for _, dependency := range p.Dependencies {
			dependents[dependency] = append(dependents[dependency], i)
		}
	}
	var mark func(name string)
	mark = func(name string) {
		for _, i := range dependents[name] {
			if !units[i].Provisional {
				units[i].Provisional = true
				mark(units[i].Name)
			}
		}
	}
	for _, unit := range units {
		if unit.Status == Changes {
			mark(unit.Name)
		}
	}
}

// count counts the changes in a plan. An unrecognised action on a resource makes the unit unknown. On an output, any
// action other than no-op is an output change.
func count(plan *terragrunt.Plan) (Status, Counts) {
	var counts Counts
	for _, resource := range plan.ResourceChanges {
		switch strings.Join(resource.Change.Actions, ",") {
		case "no-op", "read":
		case "create":
			counts.Create++
		case "update":
			counts.Update++
		case "delete,create", "create,delete":
			counts.Replace++
		case "delete":
			counts.Destroy++
		case "forget":
			counts.Forget++
		case "forget,create":
			counts.Forget++
			counts.Create++
		default:
			return Unknown, Counts{}
		}
		// These come on top of the action, which is often no-op.
		if resource.Change.Importing != nil {
			counts.Import++
		}
		if resource.PreviousAddress != "" {
			counts.Move++
		}
	}
	for _, output := range plan.OutputChanges {
		if strings.Join(output.Actions, ",") != "no-op" {
			counts.Output++
		}
	}
	if counts == (Counts{}) {
		return NoChanges, counts
	}
	return Changes, counts
}
