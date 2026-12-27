package result

// Kind is what a run does.
type Kind string

// The kinds of run that exist. Only an apply changes infrastructure.
const (
	// KindPlan plans every unit.
	KindPlan Kind = "plan"
	// KindDrift plans every unit to find out whether the infrastructure still matches the code.
	KindDrift Kind = "drift"
	// KindApply plans every unit for the record, and then applies them all.
	KindApply Kind = "apply"
)
