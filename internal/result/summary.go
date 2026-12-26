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
}

// PublicUnit is one unit in a PublicSummary.
type PublicUnit struct {
	Name        string `json:"name"`
	Status      Status `json:"status"`
	Provisional bool   `json:"provisional"`
	// Counts is nil if the unit wasn't planned, because zeros would look like a unit without changes.
	Counts *Counts `json:"counts,omitempty"`
}

// Completion says whether a run covered every unit.
type Completion string

const (
	Complete   Completion = "complete"
	Incomplete Completion = "incomplete"
)

// Summarise returns the public summary of a run. pr is 0 unless the run is for a pull request. A run that failed before
// its units were known has none, so nothing is known about its risk either.
func Summarise(runID string, kind Kind, pr int, commit string, tools terragrunt.Versions, units []Unit) PublicSummary {
	summary := PublicSummary{Schema: 1, RunID: runID, Kind: kind, PR: pr, Commit: commit, Result: Complete, Risk: RunRisk(units), Tools: tools}
	if len(units) == 0 {
		summary.Result, summary.Risk = Incomplete, High
	}
	for _, unit := range units {
		public := PublicUnit{Name: unit.Name, Status: unit.Status, Provisional: unit.Provisional}
		if unit.Status.Planned() {
			public.Counts = &unit.Counts
		} else {
			summary.Result = Incomplete
		}
		summary.Units = append(summary.Units, public)
	}
	return summary
}
