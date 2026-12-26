package result

// Kind is what a run does.
type Kind string

// The kinds of run that exist. Neither changes any infrastructure.
const (
	// KindPlan plans every unit.
	KindPlan Kind = "plan"
	// KindDrift plans every unit to find out whether the infrastructure still matches the code.
	KindDrift Kind = "drift"
)
