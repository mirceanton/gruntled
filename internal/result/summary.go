package result

import "github.com/mirceanton/gruntled/internal/terragrunt"

// PublicSummary is the only result of a run that may be published. It must never get a field for error text, resource
// names or plan contents. Its JSON is summary.json, as documented in section 6 of docs/design.md.
type PublicSummary struct {
	Schema int    `json:"schema"`
	RunID  string `json:"run_id"`
	Kind   Kind   `json:"kind"`
	// PR is the pull request that was planned, or 0.
	PR int `json:"pr,omitempty"`
	// Commit is empty if no commit matches what was planned.
	Commit string              `json:"commit,omitempty"`
	Result Completion          `json:"result"`
	Risk   Risk                `json:"risk"`
	Tools  terragrunt.Versions `json:"tools"`
	Units  []PublicUnit        `json:"units"`
	// RemovedUnits names the units that the pull request deletes. Their resources stay, and no plan shows them.
	RemovedUnits []string `json:"removed_units,omitempty"`
	// NotPlanned says why there are no units, if that is known and public.
	NotPlanned NotPlanned `json:"not_planned,omitempty"`
}

// NotPlanned is a public reason why nothing was planned.
type NotPlanned string

const (
	// Fork means that the pull request comes from another repo, whose code must never run.
	Fork NotPlanned = "fork"
	// OtherBranch means that the pull request targets a branch that is never applied. Nothing is published about it.
	OtherBranch NotPlanned = "other_branch"
	// NoInfrastructureChanges means that the pull request changes nothing that a plan reads.
	NoInfrastructureChanges NotPlanned = "no_infrastructure_changes"
	// MergeConflict means that the pull request can't be merged into the branch that it targets.
	MergeConflict NotPlanned = "merge_conflict"
	// CommittedState means that the pull request contains a file in which OpenTofu keeps a state that it couldn't save.
	CommittedState NotPlanned = "committed_state"
	// UnsavedState means that the plan left a state that may not have been saved, so it isn't repeated.
	UnsavedState NotPlanned = "unsaved_state"
	// AppliesBlocked means that an apply didn't start, because an earlier one may not have saved a state.
	AppliesBlocked NotPlanned = "applies_blocked"
	// NotConverged means that drift wasn't checked, because the last apply didn't succeed.
	NotConverged NotPlanned = "not_converged"
	// GaveUp means that every attempt to plan the commit failed, or never ended, for a reason that isn't certain.
	GaveUp NotPlanned = "gave_up"
)

// These are for an apply that was stopped, or that never said how it ended, because gruntled was killed or couldn't save it. Then they say
// what the next server knows about it.
const (
	// KilledEarly means that no unit was being applied yet. An apply that is stopped then has this too.
	KilledEarly NotPlanned = "killed_early"
	// KilledSafely means that something may have been applied, but every state is saved.
	KilledSafely NotPlanned = "killed_safely"
	// KilledUnsafely means that a state may be lost.
	KilledUnsafely NotPlanned = "killed_unsafely"
	// KilledLate means that every unit was applied.
	KilledLate NotPlanned = "killed_late"
	// ResultLost means that nothing is known, except that every state is saved.
	ResultLost NotPlanned = "result_lost"
)

// ApplyEnds holds the reasons that only an interrupted apply can have. One that was stopped at its time limit can have KilledUnsafely too.
var ApplyEnds = []NotPlanned{KilledEarly, KilledSafely, KilledUnsafely, KilledLate, ResultLost}

// MaxAttempts is how often one commit is tried before GaveUp.
const MaxAttempts = 5

// PublicUnit is one unit in a PublicSummary.
type PublicUnit struct {
	Name        string `json:"name"`
	Status      Status `json:"status"`
	Provisional bool   `json:"provisional"`
	// Counts is nil if the unit wasn't planned, because zeros would look like a unit without changes.
	Counts *Counts `json:"counts,omitempty"`
	// PlannedCounts replaces Counts in an apply. It is what the plan before the apply found, not what was applied.
	PlannedCounts *Counts `json:"planned_counts,omitempty"`
}

// Completion says whether a run covered every unit and, for a drift check that did, what it found.
type Completion string

const (
	// Complete means that every unit was planned, or applied by an apply. A drift check says Clean or Drifted instead.
	Complete Completion = "complete"
	// Clean means that no unit has changes.
	Clean Completion = "clean"
	// Drifted means that at least one unit has changes.
	Drifted Completion = "drifted"
	// Incomplete means that at least one unit wasn't planned or applied, whatever the others show.
	Incomplete Completion = "incomplete"
)

// completion returns the result of a run with these units.
func completion(kind Kind, units []Unit) Completion {
	if len(units) == 0 {
		return Incomplete
	}
	changed := false
	for _, unit := range units {
		if kind == KindApply && unit.Status != Applied || kind != KindApply && !unit.Status.Planned() {
			return Incomplete
		}
		changed = changed || unit.Status == Changes
	}
	switch {
	case kind != KindDrift:
		return Complete
	case changed:
		return Drifted
	default:
		return Clean
	}
}

// Summarise returns the public summary of a run. pr is 0 unless the run is for a pull request. A run that failed before
// its units were known has none, so nothing is known about its risk either.
func Summarise(runID string, kind Kind, pr int, commit string, tools terragrunt.Versions, units []Unit) PublicSummary {
	summary := PublicSummary{Schema: 1, RunID: runID, Kind: kind, PR: pr, Commit: commit, Result: completion(kind, units), Risk: RunRisk(units), Tools: tools}
	if len(units) == 0 {
		summary.Risk = High
	}
	for _, unit := range units {
		public := PublicUnit{Name: unit.Name, Status: unit.Status, Provisional: unit.Provisional}
		switch {
		case !unit.planned():
		case kind == KindApply:
			public.PlannedCounts = &unit.Counts
		default:
			public.Counts = &unit.Counts
		}
		summary.Units = append(summary.Units, public)
	}
	return summary
}
