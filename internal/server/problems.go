package server

import "sync"

// problems remembers what was reported, so that something that stays wrong doesn't hide the details of everything else.
type problems struct {
	mu   sync.Mutex
	last map[string]string
}

// reportOnce is like report, but says nothing if the last call for the same subject had the same error. Without an error, the
// next one is reported again. subject is never shown.
func (s *server) reportOnce(subject, message string, err error, about ...any) {
	s.problems.mu.Lock()
	defer s.problems.mu.Unlock()
	if err == nil {
		delete(s.problems.last, subject)
		return
	}
	if s.problems.last[subject] == err.Error() {
		return
	}
	if s.problems.last == nil {
		s.problems.last = make(map[string]string)
	}
	s.problems.last[subject] = err.Error()
	s.report(message, err, about...)
}
