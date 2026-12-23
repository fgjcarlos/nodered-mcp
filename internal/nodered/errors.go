package nodered

// TransportError marks an HTTP exchange that failed without a complete response.
// It does not imply that a submitted write was not executed by the runtime.
// The wrapped error retains its existing (redacted) operator-facing message.
type TransportError struct {
	Err error
}

func (e *TransportError) Error() string { return e.Err.Error() }
func (e *TransportError) Unwrap() error { return e.Err }

// LoginUnreachableError reports that the admin login could not reach
// Node-RED, so the request behind it was never sent. It is deliberately not
// a TransportError and does not unwrap to the network error: for a write
// those mean "the outcome is indeterminate", and here nothing happened.
type LoginUnreachableError struct{ message string }

func (e *LoginUnreachableError) Error() string { return e.message }

// FlowConflictError reports that another client kept changing the flow under
// a single-flow write, so the write was not redeployed over it (issue #453).
//
// Each refused attempt was answered with 409 version_mismatch, which is the
// runtime's deterministic refusal: nothing was applied. Attempts says how many
// deployments were refused. The wrapped cause keeps that last *APIError, so
// the 409 status stays inspectable.
type FlowConflictError struct {
	Attempts int
	Cause    error
}

// Error is the whole operator-facing message on purpose: it says what happened
// and what to do, without the runtime's raw 409 in the way.
func (e *FlowConflictError) Error() string {
	return "another client modified the flows; retry"
}

func (e *FlowConflictError) Unwrap() error { return e.Cause }

// WriteLockRefusedError reports that a mutation gave up waiting for the
// client write lock because the caller's context was done (issue #347).
//
// Nothing was sent to the runtime, so this is not an indeterminate outcome:
// the caller knows the write did not happen. The wrapped cause keeps the
// context error, so the caller can still tell a cancellation from a
// deadline.
type WriteLockRefusedError struct {
	Cause error
}

func (e *WriteLockRefusedError) Error() string {
	return "waiting for write lock: " + e.Cause.Error() + "; no action was started"
}

func (e *WriteLockRefusedError) Unwrap() error { return e.Cause }
