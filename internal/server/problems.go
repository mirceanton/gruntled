package server

import "maps"

// problem is something that can stay wrong for long.
type problem struct {
	// key is the same as long as the problem is the same. It is never shown.
	key     string
	message string
	err     error
	about   []any
}

// reported holds the keys of the problems that were reported and may still be there. Only one goroutine may use it.
type reported map[string]bool

// update reports those of the current problems that are new, so that one that stays doesn't hide the details of others. A
// problem that goes away and comes back is new again. If the current ones aren't complete, the others may still be there.
func (r *reported) update(s *server, current []problem, complete bool) {
	now := make(reported)
	if !complete {
		maps.Copy(now, *r)
	}
	for _, p := range current {
		if !(*r)[p.key] && !now[p.key] {
			s.report(p.message, p.err, p.about...)
		}
		now[p.key] = true
	}
	*r = now
}
