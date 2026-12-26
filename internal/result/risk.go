package result

// Risk is the risk level of a run, as defined in section 6 of docs/design.md.
type Risk string

const (
	None   Risk = "none"
	Low    Risk = "low"
	Medium Risk = "medium"
	High   Risk = "high"
)

// RunRisk returns the risk level of a run with these units, which is that of its riskiest unit.
func RunRisk(units []Unit) Risk {
	var total Counts
	for _, unit := range units {
		if !unit.Status.Planned() {
			return High
		}
		total.Create += unit.Counts.Create
		total.Update += unit.Counts.Update
		total.Replace += unit.Counts.Replace
		total.Destroy += unit.Counts.Destroy
		total.Import += unit.Counts.Import
		total.Forget += unit.Counts.Forget
		total.Move += unit.Counts.Move
		total.Output += unit.Counts.Output
	}
	switch {
	case total.Destroy+total.Replace+total.Forget > 0:
		return High
	case total.Update+total.Import+total.Move > 0:
		return Medium
	case total != Counts{}:
		return Low
	default:
		return None
	}
}
