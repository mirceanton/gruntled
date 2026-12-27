package server

// problem is something that can stay wrong for long.
type problem struct {
	// key is the same as long as the problem is the same. It is never shown.
	key     string
	message string
	err     error
	about   []any
}

// known holds the keys of the problems that were there the last time that some work was done. Only one goroutine may use it.
type known map[string]bool

// report reports those of the current problems that are new, so that one that stays doesn't hide the details of others. A
// problem that goes away and comes back is new again.
func (k *known) report(s *server, current []problem) {
	now := make(known)
	for _, p := range current {
		if !(*k)[p.key] && !now[p.key] {
			s.report(p.message, p.err, p.about...)
		}
		now[p.key] = true
	}
	*k = now
}
