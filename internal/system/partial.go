package system

import "errors"

// Partial comes with an answer that has only what is not qits-system's: the nodes of the
// placement list, and what runs there (qits-5960). What the answer does not name is unknown, and
// not gone. A caller that knows nothing of it takes it for the failure that it is.
type Partial struct {
	// Err is why qits-system did not answer.
	Err error
}

func (e *Partial) Error() string {
	return "qits-system did not answer for the nodes that are not listed: " + e.Err.Error()
}
func (e *Partial) Unwrap() error { return e.Err }

// IsPartial says that the answer that came with err holds for what it names.
func IsPartial(err error) bool {
	_, ok := errors.AsType[*Partial](err)
	return ok
}
