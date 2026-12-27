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
	highest := None
	for _, unit := range units {
		switch risk := unitRisk(unit); {
		case risk == High:
			return High
		case risk == Medium, highest == None:
			highest = risk
		}
	}
	return highest
}

// unitRisk returns None only for a unit without changes. An apply of a unit that couldn't be planned first is high risk,
// because nobody knows what it changed.
func unitRisk(unit Unit) Risk {
	c := unit.Counts
	switch {
	case !unit.planned(), unit.BeforeApply != "" && unit.Status != Applied:
		return High
	case unit.Status == NoChanges, unit.BeforeApply == NoChanges:
		return None
	case c.Destroy+c.Replace+c.Forget > 0:
		return High
	case c.Update+c.Import+c.Move > 0:
		return Medium
	default:
		return Low
	}
}
