package result

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Change is how many changes of one kind there are.
type Change struct {
	Name  string
	Count int
}

// change is one kind of change in some counts.
type change struct {
	name  string
	count *int
}

// changes lists every kind of change, in the order in which they are shown. A new kind needs a field in Counts and a line
// here. The names are those in the JSON.
func (c *Counts) changes() []change {
	return []change{
		{"create", &c.Create}, {"update", &c.Update}, {"replace", &c.Replace}, {"destroy", &c.Destroy},
		{"forget", &c.Forget}, {"import", &c.Import}, {"move", &c.Move}, {"output", &c.Output},
	}
}

// Each returns every kind of change, including those that there are none of.
func (c Counts) Each() []Change {
	var all []Change
	for _, kind := range c.changes() {
		all = append(all, Change{kind.name, *kind.count})
	}
	return all
}

// Plus adds up two counts.
func (c Counts) Plus(other Counts) Counts {
	more := other.changes()
	for i, kind := range c.changes() {
		*kind.count += *more[i].count
	}
	return c
}

// mostChanges is far more than any unit has, and little enough to add up those of every unit.
const mostChanges = 1_000_000_000

// UnmarshalJSON fails if any kind of change is missing or unknown. It must never pass for zero.
func (c *Counts) UnmarshalJSON(data []byte) error {
	var saved map[string]*int
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	kinds := c.changes()
	for _, kind := range kinds {
		count := saved[kind.name]
		if count == nil || *count < 0 || *count > mostChanges {
			return fmt.Errorf("the number of changes of the kind %s isn't known", kind.name)
		}
		*kind.count = *count
	}
	if len(saved) != len(kinds) {
		return errors.New("there are changes of an unknown kind")
	}
	return nil
}
