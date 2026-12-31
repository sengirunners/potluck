package computeclient

// NoTarget means placement found no shared box binding that fits. The wrapped
// error retains the API code and hints used by existing callers. Filling says
// the pool's list of machines was still being filled (its authority has just
// started): one that fits may list itself in a moment, so the answer is not
// final.
type NoTarget struct {
	Err     error
	Filling bool
}

func (e *NoTarget) Error() string { return e.Err.Error() }
func (e *NoTarget) Unwrap() error { return e.Err }
