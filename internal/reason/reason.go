// Package reason keeps what may be said about an error in public apart from the error itself, which can name files or
// repeat what a tool or another server said.
package reason

import "errors"

type explained struct {
	text string
	err  error
}

func (e *explained) Error() string { return e.text + ": " + e.err.Error() }

func (e *explained) Unwrap() error { return e.err }

// Wrap adds a reason to an error. text can become public, so it must not come from anywhere but gruntled's own code.
func Wrap(text string, err error) error {
	return &explained{text, err}
}

// New returns an error that is nothing but its reason.
func New(text string) error {
	return &explained{text, errors.New("no details")}
}

// Of returns the reason that was added to an error last. It never returns anything else from the error.
func Of(err error) string {
	var known *explained
	if errors.As(err, &known) {
		return known.text
	}
	return "unexpected problem"
}
